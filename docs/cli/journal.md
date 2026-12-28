---
title: fullsend journal
---

# fullsend journal

Experimentally read and conditionally update the saga journal in the GitLab control repository.
It provides the storage and host-operation primitives described in
[ADR 0165](../ADRs/0165-recover-work-through-repository-owned-operation-journals.md).
It performs no inference. The JSON output is durable state only after the remote
checkpoint is accepted; a failed or ambiguous call is not permission to repeat
an external action.

## Protected host profile

Set `FULLSEND_JOURNAL_PROFILE` in trusted host installation state. Its strict JSON
fields are `forge` (`gitlab`), `base_url` (HTTPS site origin), `owner` (namespace),
`repo`, `branch`, `path` (relative JSON file), `role`, and
`experimental_gitlab` (boolean, defaults to false). Source checkouts, tracker
properties and model output cannot supply this profile. The control repository
must have GitLab visibility `private`. The journal refuses internal and public
projects, because GitLab can show their commits to people outside the project,
and stops when it cannot read the visibility. It checks on each access and
cannot hide commits already written if the project is opened up later. The
journal branch must
already exist and be protected. Every exact or wildcard rule matching the
branch must allow push and merge only to the journal writer's numeric user ID
(or nobody), with at least one push grant for the writer. Role-level, group
and deploy-key grants are refused, including
Maintainer grants. Every matching rule must explicitly grant unprotect access
only to that writer. GitLab treats an empty unprotect list as its default
policy, so the journal refuses missing or empty lists. It also refuses custom
member-role grants. An overlapping permissive rule blocks access. The
credential must be able to read the project, list protection rules and
identify its user.
Named-user protection grants require
[GitLab Premium or Ultimate](https://docs.gitlab.com/user/project/repository/branches/protected/#in-a-project).
Instances without these grants cannot host this journal backend.
Set `experimental_gitlab` to `true` only for a controlled trial. Serialize all
journal mutations externally under one shared lock per journal, for example a
single GitLab CI resource group when all writers run in the same project. The
Files API checks `last_commit_id` separately from the branch update, so
concurrent writers can lose updates. Hosted conformance remains pending.

The rule checks see only the rules in place at each access. GitLab lets a
Maintainer or Owner of the control project, or anyone whose custom role has
the `admin_protected_branch` permission,
[add another rule](https://docs.gitlab.com/user/project/repository/branches/protected/#use-wildcard-rules)
that matches the journal branch. GitLab applies the most permissive matching
rule, so such a rule can open the branch and be removed again between two
accesses. The journal does not check who holds those roles and cannot tell
afterwards that a rule was added and removed. Everyone who holds them is
therefore inside the journal's trust boundary: members added directly,
[inherited or through an invited group](https://docs.gitlab.com/user/project/members/),
and access tokens with those roles. So are the instance's administrators.
Give those roles on the control project only to people and tokens you trust
with the journal. GitLab's
[audit events](https://docs.gitlab.com/user/compliance/audit_event_types/#source-code-management)
record when a protection rule is added or removed, but the journal does not
read them.

The profile selects its exact scope; there are no command flags to redirect
writes elsewhere.

Register `role` as a custom identity through the existing protected
`FULLSEND_GITLAB_ROLE_REGISTRY`, with `write_repository` capability and its own
secret reference. The built-in Analyst, Poller and Coder roles are refused for
this journal command. The writer token and GitLab user must differ from every
other registered role whose credential is available on the host. The client
compares token values and verifies those users through GitLab before access;
unverifiable identities stop the operation. Keep the independent writer's
credentials outside assessment sandboxes. Journal credentials stay on trusted hosts. The client
rechecks scope, current profile, authenticating credential, repository
visibility and branch protection on access. Neither ambient `GITLAB_TOKEN` nor
a local database is a fallback.

Missing storage reports `journal not initialized`. Inspect the control branch
and its history before initializing or recovering missing state; never recreate
a previously used journal to bypass recovery. Initialization reports
`journal control branch missing` when the branch has not been provisioned.

## Operations

```sh
fullsend journal initialize
printf '%s' '{"phase":"admitted"}' | fullsend journal admit \
  --id case-001 --binding "reviewed-input-digest"
fullsend journal claim --id case-001 --owner controller-001 --ttl 5m
fullsend journal read --id case-001
```

`initialize` creates the journal on the pre-provisioned branch and refuses an
occupied path. Missing or corrupt existing state requires operator recovery;
ordinary commands never initialize or reset it.

After admission and claim, leased mutations require `--id`, `--owner` and the
`--generation` returned by `claim`. `admit` and `claim` use the flags in the table:

| Operation | Other flags / standard input |
| --- | --- |
| `admit` | `--binding`; bounded JSON data on stdin |
| `claim` | `--owner`, optional `--ttl` (default 5m, maximum 24h) |
| `renew` | Optional `--ttl` (default 5m, maximum 24h); extends the lease, never shortens it |
| `release` | Releases the current lease |
| `update` | Bounded replacement domain data on stdin; retains budgets/effects |
| `rebind` | `--binding` plus new reviewed domain data on stdin; preserves consumed bounds and effects |
| `intent` | `--effect-id`, `--kind`, `--binding` |
| `effect` | `--effect-id`, `--status`; confirmed receipt JSON on stdin |
| `spend` | `--counter`, `--limit`; consumption survives later attempts |
| `read` | Optional `--with-metadata`; no mutation flags or stdin |

`renew` moves the end of the lease to `--ttl` from now only when that is later
than its current end. Otherwise it returns the lease unchanged and writes
nothing, so a renewal with the default `--ttl` cannot cut short a lease that
was claimed for longer. Use `release` to give a lease up early.

The effect states are `intended`, `in_flight`, `ambiguous` and `confirmed`.
While writers are serialized, transition checks and immutable receipts prevent
a stale owner or repeated in-flight admission from authorizing another external
write. The CLI retries a
mutation at most twice (three attempts total), only when the conditional write
was definitively rejected. It reloads state and rechecks all predicates on each
attempt, with short cancellation-aware backoff. It reads stdin once. Initialization and reads are not
replayed. Exhausted conflicts still require caller recovery; do not force-push or
merge competing JSON claims. These retries do not invoke an agent or repeat an
external action.

The GitLab Files API adapter recognizes exact HTTP 400 rejection
messages. The recognized reference-update messages are
`9:reference update: reference does not point to expected object.` and
`Could not update refs/heads/<branch>. Please refresh and try again.` for the
requested branch. File-revision and file-exists recognition also depends on
exact English text. Generic HTTP 409, localized HTTP 400, and other unrecognized rejection
responses are treated as uncertain. Use an English response locale for trials that require these
automatic retries. Hosted verification across GitLab versions is pending.

A lost acknowledgement or failed checkpoint verification returns
`journal checkpoint outcome uncertain` and is never automatically retried. Mixed
conflict/unknown errors, invalid readback, and changes to the target record stay
uncertain. Ownership, binding, integrity and budget failures do not retry either.
Malformed stored record data is an integrity failure. A valid parent that no
longer matches the required binding or data digest is a binding failure.
Reads and write verification resolve the configured branch through GitLab’s
branch API and read the file at the reported commit. This avoids ambiguity
when a tag has the same name.

The backend keeps all authority in one bounded document, using GitLab's file
revision guard in deployments that serialize writers. After an acknowledged Engine
write, it validates the readback document and its exact intended record; unrelated
records may advance. Direct backend callers retain whole-document verification.

A checksum detects accidental corruption; it does not authenticate an actor.
Protected storage and current host authorization remain required. No delivery
or publication guarantee is described as exactly once.

### Bind child mutations to current parent admission

Promotion controllers can pass all three flags on journal commands:

```text
--require-record CASE_ID --require-binding MANIFEST_DIGEST --require-data-digest PARENT_DATA_SHA256
```

Use `fullsend journal read --id CASE_ID --with-metadata` to obtain
`{"record":{...},"data_digest":"..."}`. Pass `data_digest` directly to
`--require-data-digest`; `record` has exactly the ordinary read representation.
Without the flag, read output is unchanged. The flag is accepted only for `read`.

The digest is SHA256 of `json.Marshal(record.Data)`: compact JSON with Go's
HTML escaping, preserving object key order and number spellings. Parsing and
reserializing the data in another language can change those bytes. Go callers
can use `journal.RecordDataDigest(record.Data)`. Storage indentation does not
affect the digest.
Every mutation checks all parent requirements on its fresh loaded snapshot, including idempotent no-op paths, and again in the
whole-document conditional write when it writes one. While writers are serialized, a changed
parent rejects the mutation. A
concurrent revision conflict can trigger the bounded transaction retry above;
a newly stale parent then fails its fresh check. This does not retry a model call
or external publication.
Reads remain available for recovery even after a parent changes. Requirements
cannot refer to the mutated record itself. They supplement the child operation's
own ownership generation and do not replace source, Jira or human-approval gates.

## Integration and acceptance boundary

Installing fullsend does not activate a journal, add schedules, or journal ordinary
agent runs. A workflow must install a protected host profile, explicitly admit
work, supply authorized host adapters and reconcile its external effects. The
journal records intent and receipts; it never performs those external actions.
Assessment sandboxes and their pre/post scripts must not inherit the journal
writer credential merely because they participate in a workflow.

The storage backend is initially GitLab only. GitHub and Forgejo source targets
remain independent of the journal location; their control-journal backends stay
unsupported pending conformance. No journal access to source repositories is
needed. Local fake-backend and HTTP-adapter tests do not establish hosted
acceptance.

> **Planned:** Hosted cross-machine conformance and end-to-end workflow migration
> remain tracked in [#9253](https://github.com/fullsend-ai/fullsend/issues/9253).

Store only bounded identities, digests and receipts. Checksums detect corruption,
not a writer's identity. Protected storage and host authorization supply that
boundary, and [everyone who can add a protection rule](#protected-host-profile)
is inside it. Run artifact-level filters do not remove data from journal commits.
Use a separately authorized immutable evidence store when recovery evidence
cannot be retained in run artifacts. Retention, reader access and compaction are
installation responsibilities; exhaustion holds work rather than discarding
unresolved operations.

This initial command does not create journal-operation trace spans or capture
journal payloads into telemetry. A journal receipt is not a replacement for the
run's detailed telemetry or proof of a domain outcome.

> **Planned:** Journal-operation trace spans, journal/run trace correlation and
> metadata-only instrumentation remain implementation work in
> [#9253](https://github.com/fullsend-ai/fullsend/issues/9253).
