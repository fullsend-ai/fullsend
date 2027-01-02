# Jira poll adapter (NormalizedEvent extension)

Poll input driver mapping for Jira work items, defined in
[ADR 0063](../../../ADRs/0063-polling-based-work-discovery.md). This document
extends [NormalizedEvent v1](README.md) for `jira-poll` input drivers.

## Scope

- **In scope:** Jira **issues** polled by `fullsend poll --input-driver jira-poll`.
  Events use `entity.kind: work_item` only.
- **Out of scope:** Jira webhooks, Service Desk, sprint/board events, and forge
  change-proposal routing (e.g. `/fs-fix`) — those stages require a
  `change_proposal` entity and are triggered from forge webhooks or poll drivers
  on the code repo, not from Jira issues.

## Schema extensions

The following fields are defined in
[`normalized-event.schema.json`](normalized-event.schema.json):

| Field | Definition |
|-------|------------|
| `source.system` | Enum includes `jira` |
| `entity.key` | Optional for GitHub; **required** when `source.system` is `jira` |

When `source.system` is `jira`, `entity.key` MUST be present and match
`^[A-Z][A-Z0-9_]+-[1-9][0-9]*$` (e.g. `PROJ-123`), the Jira work item key
shape both work-item dispatch consumers require (`fullsend run`'s identity
resolution and the GitLab jira dispatch driver). Validating the shape here is
defence in depth: both consumers already refuse a non-matching key after
dispatch, so the validation gate skips such an event before dispatch instead,
whatever route served it — a custom `tracker.jira.poll.query`, or a
single-character project key such as `P-1` on a legacy Server/Data Center
deployment. The config gate's `jiraProjectKeyRe` accepts single-character
project keys, and the CLI always scopes the query to the project, so such a
project is polled on the default query too: every one of its events fails
validation and the all-invalid guard fails each cycle (see the Jira guide's
troubleshooting table). The poller's project-set validation
(`validateProjectSet`, via `config.ValidJiraProjectKey`) runs on every cycle
and accepts the same keys as the config gate, so it never intercepts
single-character keys.
One further consumer has no downstream key check: `fullsend dispatch
--input-driver json` (or `--route <agent>` with a JSON event) validates the
key at parse time, so it now rejects such a key instead of printing a route
decision that could only end in a `fullsend run` refusal (see the v1
versioning note in [README.md](README.md)).

## Top-level fields

| Field | Jira poll value |
|-------|-----------------|
| `repo` | Target repo slug from poll context (`GITHUB_REPOSITORY` or config). |
| `source.system` | `jira` |
| `source.raw_type` | Native Jira object: `issue`, `changelog` |
| `source.raw_action` | Native action when applicable: `created`, `updated`, `deleted` |
| `source.event_id` | Label transitions only: exact Jira changelog entry ID, when available (maximum 255 characters); every label changed in that entry carries the same ID |
| `source.occurred_at` | Label transitions only: changelog occurrence time from `JiraEvent.UpdatedAt`, UTC RFC3339 with nanosecond precision, when available |
| `entity.kind` | `work_item` |
| `entity.id` | Jira numeric issue id (`fields` or search result `id`) |
| `entity.key` | Issue key (`PROJ-123`) |
| `entity.url` | Browse URL (`{base}/browse/{key}`) |
| `entity.linked_change_proposal` | Omitted — Jira poll emits work-item events only |
| `actor` | Issue or changelog author (see below) |
| `transition` | Mapped semantic transition (see below) |
| `state.issue_type` | Current issue type `{id, name, is_subtask}` from `fields.issuetype`; omitted when unavailable |
| `state.labels` | Current Jira label names at event time |

## Transition mapping

| Jira signal | `transition.kind` | Sub-fields |
|-------------|---------------------|------------|
| Issue created | `opened` | — |
| Issue reopened | `reopened` | — |
| Summary/description/fields updated | `edited` | — |
| Label added | `label_changed` | `label.name`, `label.action: added` |
| Label removed | `label_changed` | `label.name`, `label.action: removed` |
| Issue closed | `closed` | — |

The poller uses new and edited Jira comment timestamps to advance the issue
checkpoint. It drops comment events before the per-issue event cap, role
resolution, normalization, and trigger matching. People request agents by
adding a label
([ADR 0096](../../../ADRs/0096-request-agents-on-jira-by-label-only.md)).

The poller drops bot events at the same point, except a label addition from
its own account or from an account that the `jira` entry's `write` or
`triage` list names by account ID
([ADR 0172](../../../ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)).
It emits such an addition with `actor.kind: bot`, and drops one with a
warning when the issue's changelog holds more than 10 of them in the 24 hours
up to it. See the v1 versioning note in [README.md](README.md#versioning).

## Actor mapping

> **ADR 0107 target contract — not yet implemented:** The bot-role and
> `role_verified` rows describe the post-migration adapter output. Current Jira
> polling remains on its existing compatibility path until the resolver is
> integrated.

| Field | Source |
|-------|--------|
| `actor.id` | Jira `accountId` (preferred) or `name` when accountId unavailable |
| `actor.kind` | For the target adapter contract, `bot` only when Jira's authoritative account metadata identifies an app or the adapter configuration identifies the authenticated poller as a verified service identity; otherwise `human`. A display-name automation pattern alone is insufficient. The current compatibility poller may retain its legacy heuristics until it adopts the ADR 0107 target implementation. |
| `actor.role` | `none` for target bots; for humans, from the source the `jira` authorization provider selects ([Authorization v1](../../authorization/v1/README.md#forge-native-permission-mapping), [ADR 0153](../../../ADRs/0153-authorize-jira-poll-actors-without-project-administration.md)): from its lists, `write` or `triage` for listed actors and `none` otherwise; from the Jira project role, `admin` for Administrators, `write` for Developers, `read` for other named project roles, `external` when the actor does not hold any project role; `none` when the role is not resolved (label additions under a `jira` entry's `labels: jira_editors`; and every event other than a label addition when a `jira` entry sets no lists and not `labels: project_roles`). With no `jira` entry, every emitted event takes its role from the Jira project role. A bot's label addition that the poller emits ([ADR 0172](../../../ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)) takes its role from the same source as a human's, except that the lists match a bot by account entry only. Cross-system identity resolution (Jira user → GitHub user → repo permission) is not performed; the Jira project is the authorization boundary for Jira-sourced events. |
| `actor.bot_role` | Provider lookup of the verified bot identity; the canonical fullsend role when recognized, otherwise `null` |
| `actor.role_verified` | `true` when bot-role or Jira project-role lookup completed, including a no-match result; `false` when resolution failed |
| `actor.is_entity_author` | `true` when actor is the issue reporter |
| `actor.is_entity_assignee` | `true` when actor is the issue's current assignee (`fields.assignee`, requested in the search fields), compared on the same identifier as `actor.id`: `accountId`, or `name` when `accountId` is unavailable; otherwise `false`, including when the issue is unassigned |

Authorization is enforced by `fullsend dispatch` per
[ADR 0054](../../../ADRs/0054-require-authorization-on-all-agent-dispatch-paths.md)
**after** normalization. The poll loop does not bypass the gate.

## Validation and skipping

The poll loop also validates each normalized event before matching triggers.
An event that fails validation (for example a non-numeric issue id, which maps
to `entity.id` 0, an `entity.key` that is not a Jira work item key (see
[Schema extensions](#schema-extensions)), or an empty `actor.id`) is skipped
with a warning rather than dispatched, because `fullsend run` cannot use an
invalid embedded event.
A skipped event is never dispatched. The issue's checkpoint advances past it
as for any other inspected event; while a failed dispatch of another of the
issue's events holds the checkpoint, the next cycle inspects it again and
repeats the warning. A cycle that skipped events and runs to completion also
logs how many of its events it skipped. A cycle in which *every* event was
dropped before dispatch for any reason — every event failed validation, every
event's trigger matching errored, or the two mixed — fails instead of
completing: the poller returns an error and advances no checkpoint, so those
events are retried next cycle and the
operator sees the failure rather than a green run that dropped them.

An issue served without a labels array (`fields.labels` null or missing) is
treated as unlabeled: the adapter maps a missing `fields.labels` to an empty
`state.labels` list. Jira does not guarantee one response shape across
deployments and field configurations, so the adapter tolerates both rather
than depending on either.

## State

- `state.issue_type` — optional current Jira issue type: `id` and `name` are
  strings of 1–255 characters; `is_subtask` is a boolean (Jira's `subtask`). The adapter omits the
  object if either string is empty or exceeds that limit. The ID is stable within the Jira instance;
  the name may be customized or renamed. This is the search snapshot, not the
  historical type at the transition timestamp. Type-only changes do not emit
  events. CEL rules SHOULD guard access with `has(event.state.issue_type)`.

- `state.labels` — label names from `fields.labels` at event time; see
  [Validation and skipping](#validation-and-skipping) for how an issue served
  without the field is treated. The
  dispatch door bounds their JSON to 1024 bytes, like the
  [GitLab dispatch payload](README.md#gitlab-dispatch-payload). Fitting
  lists stay unchanged. Overflow reserves the finite set of exact fix
  stop/opt-in and triage-skip controls, including legacy aliases, plus the
  smallest valid fix budget across both spellings. Other valid budgets,
  then an ordinary-label prefix, fill the remaining space; retained labels
  keep their input order. Arbitrary `fs:*` labels get no reservation,
  and dropped labels never reach the harness on this transport. On the GitLab
  target the same labels bound is
  applied before trigger matching, so a trigger keyed on a label past the
  bound does not match: the matcher and the transported payload agree on
  the work item's labels. The GitHub target matches on the full label
  set.
- `state.change_proposal` — omitted. Change-proposal stages (`fix`, PR-linked
  `review`, merge `retro`) are forge-scoped; harness CEL triggers for those
  stages MUST require `entity.kind == 'change_proposal'` or equivalent guards.

## Execution ref projection

When `source.system` is `jira`, projection supplements the GitHub-shaped
`event_payload` fields:

| Execution ref / env | Source |
|---------------------|--------|
| `FULLSEND_WORK_ITEM_URL` | `entity.url` |
| `FULLSEND_WORK_ITEM_SOURCE` | `jira` |
| `FULLSEND_WORK_ITEM_KEY` | `entity.key` |
| `ISSUE_NUMBER` | Omit or empty — a Jira key is not a GitHub issue number |
| `GITHUB_ISSUE_URL` | Omit or empty — not a GitHub issue |
| `status-number` | `entity.id` (numeric Jira id) |

Harnesses and pre-scripts that require forge-agnostic work item URLs SHOULD use
`FULLSEND_WORK_ITEM_*` rather than forge-specific variables like
`GITHUB_ISSUE_URL`. The dispatch workflow sets `FULLSEND_WORK_ITEM_URL` and
`FULLSEND_WORK_ITEM_KEY` from the normalized entity for Jira events. For
forge-native events, the generic key and `ISSUE_NUMBER` carry the same value.

`fullsend run` reads the normalized event embedded in the dispatch payload.
On GitLab, the agent job extracts it from the signed `jira_*` dispatch payload
and passes it with `--event-file`.
For a Jira event it sets `FULLSEND_WORK_ITEM_SOURCE`, `FULLSEND_WORK_ITEM_KEY`,
and `FULLSEND_WORK_ITEM_URL` from that event, replacing any inherited values.
It also clears `ISSUE_NUMBER` before pre-scripts, post-scripts, and harness
env expansion run. Neither the numeric Jira entity ID nor the numeric suffix
of the key reaches scripts as a forge issue number. The run fails before any
script runs in three cases:

- `entity.key` is missing or is not a Jira key such as `PROJ-123`. The key
  must match `^[A-Z][A-Z0-9_]+-[1-9][0-9]*$`, so single-character project keys
  such as `P-1` are rejected.
- `entity.url` is missing or is not an `https` URL.
- The payload declares `source.system: jira`, but its normalized event fails
  validation.

For forge-native events, `fullsend run` only fills in
`FULLSEND_WORK_ITEM_SOURCE` when the caller left it unset. It uses
`source.system`, or the detected forge when no normalized event is present.

## Example

Label added to an issue:

```json
{
  "repo": "acme/platform",
  "source": {
    "system": "jira",
    "raw_type": "changelog",
    "raw_action": "updated"
  },
  "entity": {
    "kind": "work_item",
    "id": 10042,
    "key": "PROJ-123",
    "url": "https://acme.atlassian.net/browse/PROJ-123"
  },
  "actor": {
    "id": "557058:abc123def456",
    "kind": "human",
    "role": "write",
    "is_entity_author": false,
    "is_entity_assignee": false
  },
  "transition": {
    "kind": "label_changed",
    "label": {
      "name": "fs:triage:ready",
      "action": "added"
    }
  },
  "state": {
    "labels": ["needs-info", "bug", "fs:triage:ready"]
  }
}
```

## CEL triggers

Harness `trigger` expressions use the same `event` root variable as GitHub
events. On Jira, a trigger that answers a person's request tests a label
change, not a comment (see [Transition mapping](#transition-mapping)).
Example:

```yaml
trigger: >-
  event.source.system == 'jira'
  && event.transition.kind == 'label_changed'
  && event.transition.label.name in ['ready-for-triage', 'fs:triage:ready']
  && event.transition.label.action == 'added'
```

A label that the poller's own account adds matches such a trigger too
([ADR 0172](../../../ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)).
To accept only a person's label, add `&& event.actor.kind == 'human'`.

Routing logic lives on harness files per
[ADR 0061](../../../ADRs/0061-harness-cel-dispatch.md), not in poll config.

### Label event provenance

Label transitions preserve the native changelog identity and occurrence time as
optional `source.event_id` and `source.occurred_at`. With the label name and
action, these identify the observed label addition or removal even when a
label is later removed and added again. One changelog entry can add or remove
several labels, and each resulting event carries the same `source.event_id`.
The adapter does not substitute a poll timestamp or synthesize an event ID.
Legacy inputs without either value omit that field. Consumers that authorize an
exact label request must require both fields and match them, the issue identity,
`transition.label.name`, label action and actor against their protected
admission; current labels alone
cannot identify the request. These metadata fields do not supply authorization.
