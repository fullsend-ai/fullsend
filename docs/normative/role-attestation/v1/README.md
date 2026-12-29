# Role attestation v1

This normative specification defines the versioned protocol that fullsend
writers and receivers share for role attestations under
[ADR 0168](../../../ADRs/0168-authenticate-fullsend-contributions-with-role-signatures.md).
A role attestation is a signed statement that a trusted fullsend workflow, acting
as a named agent role, wrote a specific piece of content to a specific place.
Writers create attestations with Sigstore keyless signing, using the workflow's
OpenID Connect (OIDC) identity. Receivers verify them before they use the
content for dispatch.

The key words MUST, MUST NOT, SHOULD, and MAY are to be interpreted as
described in BCP 14 (RFC 2119 and RFC 8174) when, and only when, they appear in
all capitals.

## Status and scope

**v1 is provisional** until the first pull request that publishes production
carriers merges. Until then, the statement fields, canonical form, carriers,
and reason codes may change without a new version while contract gaps surface
in review. From that pull request onward, any such change requires a new
version and a reviewed migration path.

This specification covers:

- the signed statement and its fields;
- the canonical content encoding and the content digest;
- the Sigstore bundle and DSSE envelope;
- carriers and extraction for each supported platform;
- trust configuration;
- verification, fallback, unsigned-post, and replay behavior;
- the boundaries that v1 leaves open, in [Protocol boundaries](#protocol-boundaries).

This specification does not change the
[Authorization v1](../../authorization/v1/README.md) or
[NormalizedEvent v1](../../normalized-event/v1/README.md) contracts. It defines
the outcome of verification: a verified role, an absent attestation, or a
rejection. How a verified role populates normalized actor fields, such as
`actor.bot_role` and `actor.role_verified`, belongs to a versioned
authorization update. Until that update exists, the current normative
contracts apply.

### Object binding in v1

ADR 0168 asks the protocol to bind each envelope to the most specific stable
source identity that exists when the content is written. Every supported
platform assigns comment, review, and issue IDs only when it accepts the create
request. v1 puts the attestation in that same request, so it cannot contain the
new object's ID. Instead, v1 binds each attestation to the most specific
identity that exists before the request: the parent entity for comments and
reviews, and the container for new entities.

[ADR 0180](../../../ADRs/0180-bind-role-attestations-to-the-parent-identity-on-create.md)
decided that the writer signs the original create request and makes no
extra platform write solely to attach the newly assigned object ID. A receiver
verifies a create event from that attestation and does not wait for a
follow-up event or dispatch. The ADR replaces the alternative of a second,
object-bound write because it needs another platform write per contribution,
not every platform emits an event for it, and the contribution stays
unauthenticated until it succeeds. v1 accepts the replay limits this creates.
See [Replay and known limitations](#replay-and-known-limitations).

Updates differ. A comment or review that already exists has a stable ID, so
`comment.update` and `review.update` attestations bind to that object as well
as to its parent entity. See [Update binding](#update-binding).

## Terms

- **Writer** — trusted host-side fullsend code that posts content and signs it.
  A writer never runs inside the agent sandbox.
- **Receiver** — fullsend code that reads an event or object and verifies its
  attestation, for example the dispatch workflow or the Jira poller.
- **Verifying repository** — the repository whose fullsend configuration the
  receiver evaluates. For an event on that repository's own forge, this is the
  repository that received the event. For an event from an external tracker
  that a repository polls, such as Jira, it is the repository that runs the
  poller.
- **Container** — the repository, project, or Jira project that holds an
  entity.
- **Entity** — an issue, pull request, merge request, or Jira issue, identified
  as in [Trace context v1 — Identity](../../trace-context/v1/README.md#identity).
- **Profile** — the named set of platform-native fields that the digest covers
  for one kind of platform object, for example `github.issue_comment.v1`.
- **Contribution kind** — the write that the attestation authenticates:
  `comment.create`, `comment.update`, `review.create`, `review.update`,
  `entity.create`, or `entity.update`.
- **Object** — a comment or review, identified by the platform's database ID
  for it. An object exists only after its create request succeeds, so only
  update kinds can bind to it.
- **Run platform** — the CI/CD runtime that executes the signing workflow. v1
  defines `github-actions`. It is not the agent runtime that produced the
  content.
- **Carrier** — the place in the platform write where the attestation travels.

## Statement

The signed payload is an [in-toto Statement v1](https://github.com/in-toto/attestation/blob/main/spec/v1/statement.md)
with a fullsend predicate. This example signs the
[`github-issue-comment`](vectors/content-digest.json) vector: a review summary
comment on pull request `2468913570` in repository `274390431`.

```json
{
  "_type": "https://in-toto.io/Statement/v1",
  "subject": [
    {
      "name": "fullsend:content",
      "digest": {
        "sha256": "abef3974f72f056f65236f836ec646103e144bbe326bf17a4e0d4e9e9f4426aa"
      }
    }
  ],
  "predicateType": "https://fullsend.sh/attestations/role/v1",
  "predicate": {
    "attestation_id": "5f0c3a9e1d7b4e26a8c91f02b3d4e5f6",
    "source": {
      "system": "github",
      "instance": "https://github.com"
    },
    "target": {
      "container": "274390431",
      "entity": {
        "kind": "change_proposal",
        "id": "2468913570"
      }
    },
    "contribution": {
      "kind": "comment.create",
      "profile": "github.issue_comment.v1"
    },
    "role": "review",
    "run": {
      "platform": "github-actions",
      "invocation": "https://github.com/acme/widgets/actions/runs/12345678901/attempts/1"
    }
  }
}
```

| Field | Rule |
|-------|------|
| `_type` | Exactly `https://in-toto.io/Statement/v1`. |
| `subject` | Exactly one entry. `name` is exactly `fullsend:content`. `digest` has exactly one member, `sha256`: 64 lowercase hex characters, the [content digest](#content-digest). |
| `predicateType` | Exactly `https://fullsend.sh/attestations/role/v1`. Another `https://fullsend.sh/attestations/role/` version rejects with `unsupported-version`; any other value rejects with `malformed`. |
| `predicate.attestation_id` | 32 lowercase hex characters, not all zero. The writer draws it from a cryptographic random source for each signing operation. |
| `predicate.source.system` | `github`, `gitlab`, `forgejo`, or `jira`: the platform that receives the write. |
| `predicate.source.instance` | The normalized deployment base URL of that platform, following the instance rules in [Trace context v1 — Identity](../../trace-context/v1/README.md#identity). |
| `predicate.target.container` | The container's database ID as a decimal string in `[1, 2^63−1]`, without leading zeros: the GitHub or Forgejo repository `id`, the GitLab project `id`, or the Jira project `id`. Names and paths are never used. |
| `predicate.target.entity` | Present or absent according to the [binding table](#binding-by-contribution-kind). When present, `kind` is `work_item` or `change_proposal`, and `id` is the entity's database ID as a decimal string, following Trace context v1. For a GitHub pull request this is the pull-request ID, never the issue-space ID. For GitLab it is the database `id`, never the IID. |
| `predicate.target.object` | Present only for `comment.update` and `review.update`; absent otherwise. `kind` is `comment` or `review`, and `id` is the object's database ID as a decimal string in `[1, 2^63−1]`, without leading zeros: the GitHub or Forgejo comment or review `id`, the GitLab note `id`, or the Jira comment `id`. It is never a node ID, URL, or number within the entity. |
| `predicate.contribution.kind` | `comment.create`, `comment.update`, `review.create`, `review.update`, `entity.create`, or `entity.update`. |
| `predicate.contribution.profile` | One of the [profiles](#profiles). The profile's platform must equal `source.system`, and the profile must allow the contribution kind; a profile that does not allow it rejects with `kind-mismatch` at [verification](#verification) step 11. |
| `predicate.role` | The canonical role of the agent that produced the content, from the same vocabulary as ADR 0107's `actor.bot_role`, for example `triage`, `coder`, `review`, or `fix`. It matches `^[a-z][a-z0-9-]{0,62}$`. Trusted host-side dispatch code supplies it. It never comes from the model or from agent output. |
| `predicate.run.platform` | The CI/CD platform that ran the signing workflow. Exactly `github-actions`; agent runtimes never appear here. Any other value, including the reserved names `gitlab-ci` and `forgejo-actions` (see [Run platforms](#run-platforms)), rejects with `unsupported-version`. |
| `predicate.run.invocation` | The run invocation URI of the signing run, in the [format of its run platform](#run-platforms). It must equal the certificate's Run Invocation URI (see [Certificate claims](#certificate-claims)). |

Receivers parse the statement strictly. A duplicate member, an unknown member
at any level, a missing required member, or a value of the wrong JSON type
rejects with `malformed`. The statement must be valid UTF-8 JSON (RFC 8259).

### Binding by contribution kind

| Kind | `target.entity` | `target.object` | What the attestation authenticates | Events it applies to |
|------|-----------------|-----------------|------------------------------------|----------------------|
| `comment.create` | The parent entity of the new comment | Absent | A new comment on that entity | Comment created (GitHub `issue_comment` `created`, GitLab note created, Forgejo comment created, Jira comment created) |
| `comment.update` | The parent entity of the comment | The comment | The new full content of that existing comment | Comment edited (GitHub `issue_comment` `edited`, GitLab note updated, Forgejo comment edited, Jira comment updated) |
| `review.create` | The change proposal | Absent | A new submitted review on that change proposal | Review submitted (GitHub `pull_request_review` `submitted`, Forgejo review submitted) |
| `review.update` | The change proposal | The review | The new full content of that existing submitted review | Review edited (GitHub `pull_request_review` `edited`) |
| `entity.create` | Absent | Absent | A new entity in the container | Entity opened or created (GitHub `issues` `opened`, GitLab issue opened, Jira issue created) |
| `entity.update` | The updated entity | Absent | A new title or body on that entity | Entity edited, when the event changes a profile field |

An attestation authenticates one write. It does not authenticate a later
event on the same object, such as a later edit, a label change, or a reaction.
Events outside the table, such as label changes and reactions, are not
described by any attestation: the receiver ignores a carrier on them and
evaluates the event actor through the path it would use for any other event.
This is not a fallback from an invalid attestation.

For an event that the table does list, the event determines the contribution
kind that the attestation must carry: a create or submit event requires a
`*.create` kind, and an edit event requires the matching `*.update` kind. A
statement with any other kind rejects with `kind-mismatch`.

### Update binding

A `comment.update` or `review.update` attestation authenticates a state
change of an object that already exists. It binds three things:

- **The object.** `target.object` names the comment or review by its database
  ID, and `target.entity` names its parent. Both come from the update request
  that the writer is about to send, so the writer needs no information that the
  platform assigns later. The receiver resolves the object's own ID and parent
  from the event or a trusted adapter and requires both to match. An update
  attestation therefore cannot be copied to another comment or review, or
  moved to another entity.
- **The full new content.** The digest covers every field of the object's
  profile, as the object will be after the update, not a difference from the
  previous state. For a review, `state` and `commit_id` are the values that
  the platform reports for the existing review at the time of signing. A
  platform that edits only the review body leaves them unchanged. The writer
  never signs `state` or `commit_id` values it has not read from the platform
  for that review.
- **The time of the update.** [Freshness](#freshness) compares the signing
  time with the object's update time, so an attestation does not authenticate
  an arbitrary later state of the same object.

The update request carries a new carrier, which replaces the previous one. The
writer builds the new content from the canonical body, not from the stored raw
body, so it never copies an earlier carrier forward. An update that a human
makes by editing the body in the platform user interface has no valid carrier
for the new content. The receiver treats the carrier it finds, if any, as for
any other body and the digest check decides the outcome.

An update attestation does not authenticate the create event of the same
object, and a create attestation does not authenticate a later update.

## Content digest

### Profiles

A profile names the platform-native fields that the digest covers. Each
profile covers the fields as the platform stores them, after the adapter's
conversion. For Jira, that means the Atlassian Document Format (ADF) document
that the adapter produced from Markdown, not the Markdown.

| Profile | Platform object | Fields | Kinds |
|---------|-----------------|--------|-------|
| `github.issue_comment.v1` | Issue or pull-request conversation comment | `body` (text) | `comment.create`, `comment.update` |
| `github.pull_request_review.v1` | Submitted pull-request review | `body` (text), `state` (`APPROVED`, `CHANGES_REQUESTED`, or `COMMENTED`), `commit_id` (lowercase hex commit SHA) | `review.create`, `review.update` |
| `github.issue.v1` | Issue | `title` (text), `body` (text) | `entity.create`, `entity.update` |
| `gitlab.note.v1` | Issue or merge-request note | `body` (text) | `comment.create`, `comment.update` |
| `gitlab.issue.v1` | Issue | `title` (text), `description` (text) | `entity.create`, `entity.update` |
| `forgejo.issue_comment.v1` | Issue or pull-request comment | `body` (text) | `comment.create`, `comment.update` |
| `forgejo.pull_review.v1` | Submitted pull-request review | `body` (text), `state` (`APPROVED`, `REQUEST_CHANGES`, or `COMMENT`), `commit_id` (lowercase hex commit SHA) | `review.create` |
| `forgejo.issue.v1` | Issue | `title` (text), `body` (text) | `entity.create`, `entity.update` |
| `jira.comment.v1` | Issue comment | `body` (ADF) | `comment.create`, `comment.update` |
| `jira.issue.v1` | Issue | `summary` (text), `description` (ADF, omitted when the issue has no description) | `entity.create`, `entity.update` |

The review `state` is the state the platform reports for the submitted review,
not the request verb. For example, a GitHub `REQUEST_CHANGES` request produces
the state `CHANGES_REQUESTED`. Binding the state prevents a signed comment-only
review body from authenticating a changes-requested review. Binding
`commit_id` ties the review to the head commit it reviewed.

Labels, assignees, milestones, reactions, inline review comments, and other
fields are outside every v1 profile. Labels keep their separate authorization
path.

### Canonical field values

Canonicalization is a pure function of the field value and its type. It does
not depend on which platform returned the value. The
[platform rules](#platform-canonicalization) below list the variation each rule
exists to remove.

- **Text fields** (`body`, `description`). The value must be valid UTF-8.
  Replace each CRLF pair, then each remaining CR, with LF. Then remove every
  trailing U+0020 (space), U+0009 (tab), and U+000A (LF). Apply no other
  change: no Unicode normalization, no leading-whitespace trimming, and no
  Markdown processing. A missing or null text field is the empty string.
- **Line fields** (`title`, `summary`). The value must be valid UTF-8. Replace
  line endings as for text fields, then remove every leading and trailing
  U+0020, U+0009, and U+000A. Apply no other change. A writer MUST refuse to
  sign a line field that still contains U+000A after this step.
- **ADF fields** (`jira.comment.v1` `body`, `jira.issue.v1` `description`).
  Apply the [ADF canonicalization](#adf-canonicalization) to the ADF JSON
  document. A missing or null `jira.issue.v1` `description` is omitted from
  `fields`. Any other missing ADF field rejects with `digest-mismatch`. ADF
  text is never changed.
- **Enumerated and hex fields.** Use the exact string the profile lists.

#### ADF canonicalization

The input is an ADF document: a JSON object with `type` equal to `doc`,
`version` equal to `1`, and a `content` array. Any other input has no canonical
form. A writer MUST refuse to sign it, and a receiver rejects with
`digest-mismatch`. Apply these steps in order to the document and to every
node and mark inside it:

1. Remove the `localId` member of every `attrs` object. Then remove every
   `attrs` object that has no members.
2. Sort each `marks` array by the mark's `type` in ascending code-point order,
   breaking ties by the code-point order of the mark's JCS serialization.
   Remove a `marks` array that has no entries.
3. Remove every `text` node whose `text` is the empty string.
4. In each `content` array, replace every run of adjacent `text` nodes whose
   `marks` are equal after step 2 with one `text` node whose `text` is the
   concatenation, in order.
5. Remove every trailing node of the top-level `content` array that is a
   `paragraph` with no `content` member or an empty `content` array and no
   `attrs`. The top-level `content` array may end up empty.

The result then goes into the canonical document and through JCS, which fixes
member order and number and string serialization. The steps remove only
server-assigned identifiers and variation in how equivalent ADF is split or
ordered. They never change visible text, node types, or any other attribute.
If a platform returns ADF that differs in any other way from what the writer
sent, the digest does not match and the receiver rejects.

#### Platform canonicalization

The rules above apply to every platform. The table lists the variation that
each platform's adapter must tolerate and the rule that removes it. A
platform is not required to produce this variation; the rules define the
canonical form whether or not it does.

| Platform | Variation that the canonical form removes | Rule |
|----------|-------------------------------------------|------|
| GitHub, GitLab, Forgejo | Line-ending conversion between the request and what a webhook or API returns | Text and line fields: CRLF and CR become LF |
| GitHub, GitLab, Forgejo | Trailing whitespace and trailing blank lines at the end of a body | Text fields: trailing space, tab, and LF are removed |
| GitHub, GitLab, Forgejo, Jira | Leading and trailing whitespace around a title or summary | Line fields: leading and trailing space, tab, and LF are removed |
| Jira | Server-assigned `localId` values on nodes | ADF step 1 |
| Jira | Different order of marks on the same text | ADF step 2 |
| Jira | Empty text nodes, and one run of text split across adjacent nodes with the same marks | ADF steps 3 and 4 |
| Jira | Trailing empty paragraphs at the end of a document | ADF step 5 |

Any difference outside these rules, including Unicode normalization, makes the
digest differ and the receiver rejects with `digest-mismatch`. The
[content-digest vectors](vectors/content-digest.json) pin every rule above
with inputs, canonical bytes, and digests, including pairs of different
platform representations that must produce the same digest.

### Canonical document and digest

The canonical document is a JSON object with exactly three members:

```json
{
  "fields": { "<field>": "<canonical value>" },
  "profile": "<profile name>",
  "protocol": "fullsend.role-attestation.content.v1"
}
```

`fields` contains exactly the profile's fields, apart from the omitted Jira
description. Serialize the document with the JSON Canonicalization Scheme
(JCS, RFC 8785). The **content digest** is the lowercase hex SHA-256 of the JCS
output bytes. The `profile` and `protocol` members separate the digests of
different profiles and protocol versions, so the same text cannot be presented
as two different kinds of object.

The digest never covers the carrier. For body carriers, the writer computes the
digest before it adds the carrier. The receiver removes the carrier before it
computes the digest. Jira entity properties are never profile fields, so the
`fullsend.attestation` and `fullsend.write-id` properties are outside the
digest.

### Writer and receiver rules

- The writer computes the digest over the canonical form of the exact field
  values it sends, after every conversion. It needs no read-back from the
  platform. Any change to content after signing, such as a fallback body after
  a failed inline-comment submission, requires a new signing operation.
- The writer MUST refuse to sign text whose canonical value ends with a line
  that begins with `<!-- fullsend:attestation:`. Such content would be
  ambiguous with a carrier.
- A receiver computes the digest from the values in the event payload when the
  payload carries every profile field in full. Otherwise it reads them through
  a trusted platform adapter. A later edit can therefore make a create event
  fail with `digest-mismatch`; that failure is closed by design.
- An implementation MUST produce the canonical bytes and digest of every
  [content-digest vector](vectors/content-digest.json) from its input fields.
  Each vector is deterministic: it needs no network access, platform call, or
  external service. The receiver never weakens a digest to tolerate a platform
  difference that the [canonicalization rules](#canonical-field-values) do not
  cover.

## Signature envelope

The writer signs the statement with `sigstore-go` and produces a Sigstore bundle:

- The bundle media type is `application/vnd.dev.sigstore.bundle.v0.3+json`.
  Earlier bundle versions reject with `bundle-invalid`.
- The bundle content is a DSSE envelope with `payloadType`
  `application/vnd.in-toto+json` and the JCS-serialized statement as its
  payload. The envelope has exactly one signature.
- Each signing operation uses a new ephemeral key pair. The private key never
  leaves the writer's memory, and the writer discards it after the operation.
  Fullsend provisions no long-lived signing key for any role.
- The verification material is the Fulcio-issued leaf certificate.
- The bundle contains at least one transparency-log entry with an inclusion
  proof, and at least one verified timestamp. The timestamp is either the
  log's integrated time or an RFC 3161 timestamp from a trusted timestamp
  authority. The **signing time** is the earliest verified timestamp.

### OIDC token and audience

The writer requests a workflow OIDC token from its run platform. The token's
audience is the Fulcio audience of the selected Sigstore configuration:
`sigstore` for the public instance, or the configured `oidc_audience` for an
alternate one. This audience MUST differ
from the mint audience `fullsend-mint`, so a signing token cannot be exchanged
at the mint and a mint token cannot be used to sign.

Fulcio validates the token's issuer, audience, and lifetime before it issues a
certificate. Issued certificates do not necessarily contain the audience, so
receivers rely on the trusted Fulcio service to enforce it. This is why the
Fulcio service is part of the trusted configuration, and content can never
select it.

The raw OIDC token is a bearer credential. The writer MUST NOT place it in the
bundle, the statement, a carrier, a log, or a run artifact. The writer obtains
the token in the trusted host process. The token request credential and the
token MUST NOT enter the agent sandbox or reach the model.

### Certificate claims

The receiver reads these Fulcio certificate extensions. The same OIDs apply on
every run platform. The [run platform](#run-platforms) decides how the Build
Signer URI and the Run Invocation URI are formed, and `<server>` is the web
base URL of the run platform that belongs to the configured issuer.

| Certificate value | OID | Use |
|-------------------|-----|-----|
| Issuer | `1.3.6.1.4.1.57264.1.8` | Must equal the configured OIDC issuer. |
| Subject alternative name (URI) | — | Must equal the Build Signer URI. |
| Build Signer URI | `1.3.6.1.4.1.57264.1.9` | The signing workflow's identity; input to the [workflow rule](#workflow-authorization). |
| Source Repository URI | `1.3.6.1.4.1.57264.1.12` | Must be present and non-empty. |
| Source Repository Identifier | `1.3.6.1.4.1.57264.1.15` | Must equal the verifying repository's ID. |
| Source Repository Owner URI | `1.3.6.1.4.1.57264.1.16` | Must be present and non-empty, as the mint requires. |
| Run Invocation URI | `1.3.6.1.4.1.57264.1.21` | Must equal `predicate.run.invocation`. |
| Source Repository Visibility At Signing | `1.3.6.1.4.1.57264.1.22` | Must be `public` when the public Sigstore instance is used. |

A missing extension that a rule needs rejects with the reason for that rule.

### Run platforms

v1 defines one run platform, `github-actions`. `predicate.run.platform` MUST be
`github-actions`, and the receiver requires the verifying repository's run
platform to be `github-actions` as well. For an entity from an external tracker
that a repository polls, such as Jira, the verifying repository is the one that
runs the poller. A statement whose `run.platform` is `github-actions` but whose
verifying repository runs elsewhere rejects with `run-mismatch`.

| Run platform | Build Signer URI | Run invocation (`predicate.run.invocation`) | Public Sigstore default |
|--------------|------------------|---------------------------------------------|-------------------------|
| `github-actions` | `<server>/` followed by the token's `job_workflow_ref`, which is `<owner>/<repo>/.github/workflows/<file>@<ref>` | `<server>/<owner>/<repo>/actions/runs/<run_id>/attempts/<run_attempt>` | Issuer `https://token.actions.githubusercontent.com`, server `https://github.com` |

A self-hosted GitHub Enterprise Server needs an alternate Sigstore instance,
whose configuration names the issuer and `<server>`. The certificate values in
this table follow Fulcio's published claim mapping for the GitHub issuer. A
Fulcio deployment that fills the extensions differently is not compatible with
v1.

`gitlab-ci` and `forgejo-actions` are reserved names. v1 does not define the
OIDC issuer trust, the token claims, or the Fulcio certificate-extension
mapping for either, so it defines no Build Signer URI, run invocation format,
or workflow-location rule for them. A receiver rejects a statement that names
either with `unsupported-version`. A later version defines each run platform
before any receiver accepts it.

## Carriers

The writer puts the attestation in the original create or update request.
Signing never adds a second platform write: the writer does not post first and
then edit, and it does not post a second object to hold the signature.

The bundle travels as the standard base64 encoding (RFC 4648 section 4, with
padding, no line breaks) of the bundle's JSON bytes. The encoded bundle is at
most 32,000 characters, which is 24,000 decoded bytes. A longer bundle rejects
with `oversized`. When the content plus the carrier would exceed the
platform's size limit, the writer treats the write as a signing failure that
it does not retry (see [Signing failures](#signing-failures-and-unsigned-posts)).

### Markdown body carrier (GitHub, GitLab, Forgejo)

The carrier is one hidden HTML comment line at the end of the body field:

```text
<!-- fullsend:attestation:v1:<base64 bundle> -->
```

For profiles with both a title and a body, the carrier goes at the end of
`body` (GitHub and Forgejo) or `description` (GitLab). For reviews, it goes at
the end of the review body.

**Writing.** The writer computes the digest over the canonical content. It
then sends the canonical body, two LF characters, and the carrier line. When
the canonical body is empty, it sends the carrier line alone. Other hidden
markers, such as `<!-- fullsend:review-agent -->` or a trace-context carrier,
are content: they come before the attestation carrier and are covered by the
digest.

**Extracting.** The receiver processes the raw body like this:

1. Treat a missing or null body as the empty string. Replace each CRLF pair,
   then each remaining CR, with LF. Remove trailing spaces, tabs, and LFs.
2. Take the last line: the text after the final LF, or the whole body when it
   has no LF.
3. If the last line does not begin with `<!-- fullsend:attestation:`, the
   attestation is **absent**. The canonical body is the result of step 1.
4. If the last line begins with `<!-- fullsend:attestation:v<N>:` where `<N>`
   is a decimal number other than `1`, reject with `unsupported-version`.
5. The last line must match
   `^<!-- fullsend:attestation:v1:([A-Za-z0-9+/]+={0,2}) -->$` exactly.
   Otherwise reject with `malformed`. If the captured text is longer than
   32,000 characters, reject with `oversized`. If it is not valid padded
   base64, reject with `malformed`.
6. Remove the last line. Apply the text-field rule to the rest; the result is
   the canonical body.
7. If the canonical body's own last line begins with
   `<!-- fullsend:attestation:`, reject with `conflicting-carrier`.

Only the last line can be a carrier. A carrier-like line elsewhere, including a
quoted line or a code example, is ordinary content. This rule means that text
appended after a carrier makes the attestation absent rather than invalid. An
absent attestation grants nothing that the event actor would not otherwise
have, so appending text cannot raise privileges. It only removes the
attestation's effect.

### Jira entity property carrier

The carrier is the entity property `fullsend.attestation` on the Jira issue,
for `jira.issue.v1`, or on the Jira comment, for `jira.comment.v1`. Its value
is a JSON object with exactly two members:

```json
{ "version": 1, "bundle": "<base64 bundle>" }
```

The writer includes the property in the `properties` array of the same request
that creates the issue (`POST /rest/api/3/issue`), creates the comment
(`POST /rest/api/3/issue/{issueIdOrKey}/comment`), updates the comment
(`PUT /rest/api/3/issue/{issueIdOrKey}/comment/{id}`), or edits the issue
(`PUT /rest/api/3/issue/{issueIdOrKey}`). Fullsend's existing
`fullsend.write-id` property travels in the same array.

The receiver treats a missing property as **absent**. A `version` other than
`1` rejects with `unsupported-version`. An unknown member, a missing member, a
`bundle` that is not a string, or a `bundle` that is not valid padded base64
rejects with `malformed`. An encoded bundle longer than 32,000 characters
rejects with `oversized`. Jira limits each property value to 32,768 bytes, so
the bundle limit leaves room for the rest of the property value.

### Model-visible text

Receivers extract and verify the carrier before ordinary content filtering.
They then remove the carrier line from any text that a model can see, whatever
the verification outcome. Jira entity properties are never model-visible.

## Trust configuration

### Configuration block

Writers and receivers read trust configuration from the `role_attestation`
block of the effective fullsend configuration: `.fullsend/config.yaml` over
`.fullsend/config.base.yaml`. They resolve it through the existing checkout of
the configuration from the target branch, the same checkout that dispatch
already uses. They never read it from a pull-request head, an event field,
contribution content, or agent output. Content can never select or override
trust configuration.

```yaml
role_attestation:
  signing: true                          # Writers sign host-side content writes (default)
  trusted_workflow_repositories:         # Workflow hosts besides fullsend-ai/fullsend
    - acme/fullsend-workflows
  allowed_workflow_files:                # Workflow basenames that may sign, or "*"
    - reusable-dispatch.yml
    - reusable-prioritize.yml
  sigstore:                              # Alternate Sigstore instance; omit for the public one
    oidc_issuer: https://ghes.example.com/_services/token
    oidc_audience: sigstore
    server_url: https://ghes.example.com
    client_trust_config: https://config.example.com/client_trust_config.json#sha256=<64 lowercase hex>
```

| Field | Default | Meaning |
|-------|---------|---------|
| `signing` | `true` | When `true`, writers sign. When `false`, writers post without a carrier and without the unsigned notice, except that a writer refuses to update a Jira comment or issue that still carries a `fullsend.attestation` property (see [Signing failures](#signing-failures-and-unsigned-posts)). Receivers verify every present attestation whatever this value is. |
| `trusted_workflow_repositories` | empty | Repositories, as `owner/repo`, that may host the signing workflow, on the server of the run platform. `fullsend-ai/fullsend` is always trusted, as in the mint. |
| `allowed_workflow_files` | `reusable-dispatch.yml`, `reusable-prioritize.yml` | Either a list of explicit workflow file basenames, or the scalar `*`. `*` authorizes any basename; the [workflow host and file location rules](#workflow-authorization) still apply. A `*` inside a list, or any other scalar, is an invalid configuration. |
| `sigstore` | omitted | Omitted selects the [public Sigstore instance](#public-sigstore-default), unless a parent layer sets an alternate one, which an omitted field inherits. An empty mapping (`{}`) explicitly selects the public instance and overrides an inherited alternate one. Otherwise a mapping that selects an [alternate Sigstore instance](#alternate-sigstore-instance). |

The effective configuration for a repository whose configuration has no
`role_attestation` block is the default column: signing is on, the explicit
default workflow list applies, no extra workflow repositories are trusted, and
the public Sigstore instance is used. A block that sets only some fields keeps
the default for each field it omits. Verification of present attestations is
not configurable and is always on. No field makes an absent attestation a
denial: whatever the configuration, an absent attestation follows
[Migration and fallback](#migration-and-fallback).

This block is part of the protocol contract.

### Public Sigstore default

When `sigstore` is omitted, fullsend uses the public Sigstore instance:

- the trusted root and signing configuration that the public Sigstore TUF
  repository distributes, through the TUF root that `sigstore-go` embeds;
- the OIDC issuer and `<server>` that the [run platform table](#run-platforms)
  lists for the run platform;
- the Fulcio audience `sigstore`.

The public transparency log publishes each signing certificate. The
certificate names the repository, the workflow, and the run. A writer MUST NOT
sign with the public instance unless it has confirmed in the host process,
before it sends the token to Fulcio, that the repository is public. It reads
the token's repository visibility claim when the issuer provides one, and
otherwise asks the platform through its trusted adapter. For a private or
internal repository, or when the writer cannot confirm visibility, the writer
needs an alternate instance. Without one, the writer treats the write as a
signing failure that it does not retry. Receivers also require the Source
Repository Visibility At Signing extension to be `public` for public-instance
bundles, and reject other bundles with `untrusted-repository`. An issuer whose
Fulcio mapping does not set that extension therefore needs an alternate
instance.

### Alternate Sigstore instance

An alternate instance uses Sigstore's own configuration format and adds only
the few values that identify the workflow identity provider, which Sigstore
documents do not carry.

The service endpoints and the trust material come from one Sigstore
[`ClientTrustConfig`](https://github.com/sigstore/protobuf-specs/blob/main/protos/sigstore_trustroot.proto)
document (media type `application/vnd.dev.sigstore.clienttrustconfig.v0.1+json`).
It embeds a `TrustedRoot`, which holds the certificate authorities,
transparency logs, and timestamp authorities used to verify bundles, and a
`SigningConfig`, which names the Fulcio, Rekor, and optional
timestamp-authority endpoints that writers use. Fullsend defines no
replacement for either document and reads them with the members and semantics
that Sigstore defines.

The `sigstore` mapping in the `role_attestation` block adds these members:

| Member | Rule |
|--------|------|
| `client_trust_config` | Required. An HTTPS URL with a `#sha256=<64 lowercase hex>` integrity hash of the exact bytes of the `ClientTrustConfig` document. |
| `oidc_issuer` | Required. The exact issuer that certificates must carry. It must use HTTPS. |
| `oidc_audience` | Optional, default `sigstore`. The audience the writer requests and the configured Fulcio enforces. It must not be `fullsend-mint`. |
| `server_url` | Required unless `oidc_issuer` is the public default issuer of the run platform, where it is that default's `<server>`. The web base URL of the run platform that issues the tokens, used to form certificate URIs. It must use HTTPS. |

Unknown members, and a missing required member, make the configuration
invalid. The `client_trust_config` URL follows fullsend's existing
pinned-resource convention: it must use HTTPS and carry a `#sha256=` hash of
the exact bytes it returns. The pin requirement does not apply to `oidc_issuer`,
`server_url`, or the live Fulcio, Rekor, and timestamp-authority endpoints that
the integrity-protected `SigningConfig` names. Those are identifiers or
service endpoints, not documents with fixed bytes. They must still use HTTPS.
A `ClientTrustConfig` that lacks a `TrustedRoot` is invalid for receivers, and
one that lacks a `SigningConfig` is invalid for writers.

The writer reaches the alternate instance from the trusted host process, and
the configuration decides where it connects. A writer therefore connects only
to public addresses. It fetches the `ClientTrustConfig` document and sends
requests to the Fulcio, Rekor, and timestamp-authority endpoints the
`SigningConfig` names through a client that ignores environment proxies,
follows no redirect to another host or to plain HTTP, and refuses loopback,
private, link-local, and other reserved destination addresses, checked on
every connection. An alternate instance that is reachable only on an internal
network, such as the Sigstore services of a self-hosted GitHub Enterprise
Server deployment on a private network, is not usable by a v1 writer and
fails as a [trust failure](#trust-failures). v1 defines no opt-out. An
operator hosts those services, or a front end for them, at a public address. A
later version may define a narrowly scoped opt-in for internal instances.

### Trust failures

The following conditions are trust failures:

- a missing or invalid pin;
- a hash mismatch;
- an unreachable configuration or trust document;
- expired or invalid TUF metadata for the public default;
- an invalid `role_attestation` block or an invalid `ClientTrustConfig`
  document.

A receiver that meets one of these conditions while verifying a present
attestation rejects with `trust-unavailable`. A writer that meets one treats
the write as a signing failure.

## Verification

A receiver verifies a present attestation in this order. The first failing
step decides the reason code. Every reason code is a rejection.

1. **Extract** the carrier ([Carriers](#carriers)): `malformed`, `oversized`,
   `unsupported-version`, or `conflicting-carrier`.
2. **Load trust configuration** from the target-branch configuration:
   `trust-unavailable`.
3. **Verify the bundle** with `sigstore-go` against the trusted root. Check the
   DSSE signature, the certificate chain to a trusted Fulcio authority, the
   transparency-log inclusion proof, at least one verified timestamp, and
   certificate validity at the signing time: `bundle-invalid`. A bundle that
   does not parse rejects with `malformed`.
4. **Check the issuer** against the configured OIDC issuer, and the subject
   alternative name against the Build Signer URI: `untrusted-issuer`.
5. **Parse the statement** strictly ([Statement](#statement)): `malformed` or
   `unsupported-version`.
6. **Apply the mint's workflow authorization rules** to the certificate
   claims (see [Workflow authorization](#workflow-authorization)):
   `untrusted-repository` or `untrusted-workflow`.
7. **Match the run**: `predicate.run.platform` must be the expected
   [run platform](#run-platforms), and `predicate.run.invocation` must equal
   the Run Invocation URI: `run-mismatch`.
8. **Check the role**: `predicate.role` must be a role that the verifying
   repository registers, the same set ADR 0107 resolution recognizes for
   `actor.bot_role`: `unknown-role`.
9. **Resolve the binding.** Resolve the object's source system, normalized
   instance, container, and parent or entity identity through a trusted
   adapter. For a comment or review event, also resolve the object's own
   database ID. If the receiver cannot resolve them, reject with
   `unresolved`.
10. **Check the binding**: `source` and `target` must equal the resolved
    identity, following the [binding table](#binding-by-contribution-kind).
    For `entity.create`, the object's container must equal `target.container`
    and `target.entity` must be absent. For `comment.update` and
    `review.update`, `target.object` must be present and its kind and ID must
    equal the resolved object, and `target.entity` must equal the resolved
    parent. For every other kind, `target.object` must be absent:
    `binding-mismatch`.
11. **Check the kind**: the event type determines the contribution kind that
    is required ([binding table](#binding-by-contribution-kind)), the profile
    must allow that kind, and the object type must match the profile:
    `kind-mismatch`.
12. **Check the digest**: recompute the content digest and compare it with the
    statement subject: `digest-mismatch`.
13. **Check freshness**: see [Freshness](#freshness): `stale`.

When every step passes, the outcome is **verified**. The result carries the
role, the `attestation_id`, the Build Signer URI, the run invocation, and the
signing time. Diagnostics carry the reason code only. They never include
bundle bytes, certificates, or token material.

Temporary errors, such as a timeout while reading the object or fetching trust
material, reject with the reason for the step that failed. They never turn a
present attestation into an absent one.

### Workflow authorization

The receiver applies the same repository and workflow rules that the token mint
applies to OIDC tokens. It reads the inputs from the certificate instead of
from a token:

- **Repository.** The Source Repository Owner URI must be non-empty. The
  Source Repository Identifier must equal the verifying repository's ID. This
  is the repository-scoped equivalent of mint enrollment. A workflow in another
  repository fails with `untrusted-repository`, because cross-repository trust
  is deferred. For a public-instance bundle, the Source Repository Visibility
  At Signing must be `public`, or the bundle fails with `untrusted-repository`.
- **Workflow host.** Form the workflow reference from the Build Signer URI as
  the [run platform](#run-platforms) defines: remove the `<server>/` prefix to
  get `job_workflow_ref`. Compare case-insensitively. The reference must begin
  with `<repo>/`, where `<repo>` is an entry in `trusted_workflow_repositories`,
  or with `fullsend-ai/fullsend/`.
- **Workflow file.** After the host prefix, remove everything from the first
  `@`. The remaining path is the workflow file path. It must begin with
  `.github/workflows/`. The basename must equal an entry in
  `allowed_workflow_files`, compared case-insensitively, or
  `allowed_workflow_files` must be `*`, which matches any basename. `*` relaxes
  only the basename check. It never relaxes the workflow host, repository, or
  file location rules. Because v1 lets any authorized workflow assert any
  registered role, `*` widens signing authority to every workflow file in each
  trusted workflow repository. Operators SHOULD list explicit basenames where
  practical, and enabling `*` is a deliberate security-policy decision. The
  mint's `ValidateWorkflowRef` accepts `*` for the same basename check, and
  [ADR 0059](../../../ADRs/0059-public-mint-mode-with-wildcard-allowlists.md)
  dropped basename gating on purpose, because workflow provenance is the real
  security gate. This rule follows that precedent.

Workflow host and workflow file failures reject with `untrusted-workflow`. In
v1, any authorized workflow may assert any registered role, because one
reusable workflow runs every agent. A later version may restrict roles per
workflow.

### Freshness

Let `T_sign` be the signing time and `T_obj` be the platform's time for the
write: the creation time for `comment.create` and `entity.create`, the review
submission time for `review.create`, or the object's or entity's update time
(GitHub comment and issue, and Forgejo, `updated_at`; GitHub review,
GraphQL `updatedAt`; GitLab `updated_at`; Jira `updated`) for
`comment.update`, `review.update`, and `entity.update`. The
receiver reads `T_obj` from the event payload or a trusted adapter, never from
content.

GitHub's REST pull-request review representation and its
`pull_request_review` webhook review object carry only `submitted_at`, which
stays the original submission time after an edit. For a GitHub `review.update`
the receiver therefore MUST NOT use `submitted_at` or any other field of the
event payload. It takes `T_obj` from the GraphQL `PullRequestReview.updatedAt`
field, which a trusted adapter reads. The adapter requests `databaseId`,
`body`, and `updatedAt` in the same GraphQL query, so the timestamp and the
content that step 12 digests describe one revision of the review. If a later
edit has changed the review since the signed update, the digest or the
freshness check fails, and the receiver rejects.

The attestation is fresh when:

```text
T_sign − 5 minutes ≤ T_obj ≤ T_sign + 15 minutes
```

Otherwise reject with `stale`. The check compares two recorded times, not the
current time, so a receiver can still verify an older object later. A writer
whose platform write is still failing 15 minutes after signing signs again.
A writer that retries a failed write with identical content within the window
MAY reuse the attestation.

**Scenario: a late review edit.** A GitHub review is submitted at 09:00
(`submitted_at`) and edited at 11:00 by a writer that signed at 11:00:10. The
trusted adapter reads `updatedAt` as 11:00:05, which is inside the window, so
the update is fresh. A receiver that wrongly compared the signing time with
`submitted_at` would see an object time two hours before `T_sign` and reject a
valid update with `stale`.

### Outcomes

| Scenario | Outcome | Reason | ADR 0107 lookup allowed |
|----------|---------|--------|-------------------------|
| Valid attestation from an authorized workflow, bound to this object | verified | — | Not needed |
| No carrier | absent | — | Yes, only when the platform actor maps to a role |
| Unsigned post with the visible notice | absent | — | Yes, only when the platform actor maps to a role |
| Content changed after signing | reject | `digest-mismatch` | No |
| Valid signature, workflow host not trusted | reject | `untrusted-workflow` | No |
| Valid signature from another repository's workflow | reject | `untrusted-repository` | No |
| Valid signature, certificate issuer not configured | reject | `untrusted-issuer` | No |
| Comment attestation copied to another entity | reject | `binding-mismatch` | No |
| `comment.update` attestation copied to another comment on the same entity | reject | `binding-mismatch` | No |
| `comment.create` attestation on a comment edit event | reject | `kind-mismatch` | No |
| `comment.update` attestation on a comment created event | reject | `kind-mismatch` | No |
| Valid attestation whose `run.platform` is not the verifying repository's run platform | reject | `run-mismatch` | No |
| Comment-only review attestation on a changes-requested review | reject | `digest-mismatch` | No |
| Attestation posted more than 15 minutes after signing | reject | `stale` | No |
| Trust pin mismatch or trust material unavailable | reject | `trust-unavailable` | No |
| Carrier present with an unknown version | reject | `unsupported-version` | No |

A rejection denies the event as an agent-role event. A rejection MUST NOT fall
back to ADR 0107 provider lookup.

## Signing failures and unsigned posts

A writer retries transient signing failures a bounded number of times:

- at most three attempts in total, with waits of about 2 and 4 seconds between
  them, and at most 60 seconds overall;
- only for transient errors: network errors, and HTTP 429 or 5xx responses
  from the OIDC token endpoint, Fulcio, the transparency log, the timestamp
  authority, or the TUF repository.

Other failures are not retried. These include a trust failure, the
public-instance visibility rule, a missing OIDC permission, and content that
would exceed the platform size limit with the carrier.

When `signing` is `true` and signing still fails, the writer posts the content
without a carrier. It appends this visible notice to the body (for Jira, to the
ADF document that the adapter converts from the same Markdown), after a blank
line:

```markdown
> [!WARNING]
> Unsigned Fullsend content: Fullsend could not attach a role attestation.
> Automation must not treat this content as authenticated Fullsend output.
```

The notice is ordinary content. It is not evidence of anything, and no digest
covers it. A receiver treats the post as an absent attestation, as for any
unsigned object. The writer logs the failure category without token material.
The writer MUST NOT post silently without a carrier while `signing` is `true`
and signing could have been attempted.

**Updating a previously signed Jira object.** An unsigned post is only possible
when the platform write replaces the carrier along with the content. A Markdown
body carrier lives in the body, so an update that omits it removes it. A Jira
entity property is not part of the content. It persists when an update request
omits it, and v1 defines no property removal, because removal would be a
second write beyond the single write that [Carriers](#carriers) allows.
Posting unsigned new content to a Jira comment or issue that still carries a
`fullsend.attestation` property would leave the old attestation attached to
content that it does not cover, and receivers would reject the object with
`digest-mismatch`, not treat it as absent.

When a writer updates a Jira comment or issue, it reads the object's
`fullsend.attestation` property before it decides whether to sign, whatever the
`signing` setting is. The writer MUST NOT send the update, and MUST NOT post
the content unsigned, when the update would go out without a carrier and the
property is present or the writer cannot determine whether it is present. An
update goes out without a carrier in each of these cases:

- signing fails, after its retries, and the writer would post the notice;
- `signing` is explicitly `false`;
- `signing` is omitted and the writer posts without the notice because signing
  cannot work in the unconfigured-default case that this section describes below.

In each case the writer leaves the object unchanged, does not append the
notice, and logs the reason (the failure category without token material, the
`signing: false` setting, or the unconfigured-default condition) together with
the fact that it refused the update. Disabling signing therefore does not make a
previously signed Jira object editable. An operator who wants to edit it either
signs the update, or posts the new content as a new object. The unsigned post
above applies to a Jira object only when the writer has confirmed that no
`fullsend.attestation` property exists.

**Scenario: signing fails while updating a signed Jira comment.** A writer has
posted a signed Jira comment and now has new content for it. Fulcio returns
HTTP 503 on all three attempts. The comment carries `fullsend.attestation`, so
the writer sends no `PUT`, the comment keeps its earlier content and its
attestation, which still verifies against that content, and the writer logs the
refused update. When Fulcio fails the same way while the writer updates an
unsigned Jira comment that carries no property, the writer sends the new
content with the notice and no property.

**Scenario: signing is disabled before updating a signed Jira object.** An
operator sets `signing: false` after a writer posted a signed Jira comment. The
writer later has new content for that comment. It reads the comment's
properties and finds `fullsend.attestation`, so it sends no `PUT`, the comment
keeps its earlier content and its attestation, and the writer logs that it
refused the update because signing is disabled. For a Jira comment that carries
no property, the writer sends the new content with no carrier and no notice.
The same refusal and the same unsigned post apply when `signing` is omitted and
signing cannot work, which the next paragraph describes.

Signing is on by default, so a repository that never configured it can be in a
state where signing cannot work and never could: a private repository with only
the public instance. When `signing` is omitted and that is the cause, the writer
posts without a carrier and without the notice, and logs a warning that names
the condition. This is not a silent failure: it is an unconfigured default, and
receivers see an absent attestation. When `signing` is explicitly `true`, the
same condition is a signing failure and the notice applies. Every other
failure, including every transient failure after its retries, always gets the
notice.

## Migration and fallback

| Attestation | Platform actor | Result |
|-------------|----------------|--------|
| Verified | Any | The event carries the attested role. |
| Rejected (any reason) | Any | Denied as an agent-role event. No ADR 0107 lookup. |
| Absent | Maps to a registered role under ADR 0107 | ADR 0107 lookup may supply the role. |
| Absent | Human | Unchanged human authorization. |
| Absent | Bot with no registered role | Denied on non-label paths, as under ADR 0107. |
| Any, label event | Any | Label events keep their separate authorization path. Attestations play no part. |

ADR 0168 allows provider lookup for missing metadata only within an explicit
legacy migration window. v1 treats every source type as within that window,
which is why an absent attestation can still use ADR 0107. Ending the window for
a source type, so that a missing attestation denies the event, requires a later
protocol version or configuration field.

## Replay and known limitations

- **Creation replay.** An `entity.create` attestation binds the container and
  the content, not the new entity, because the platform assigns the entity ID
  after the create request. Within the freshness window, someone who can create
  issues in the same container can create a copy with the same title, body, and
  carrier. The copy verifies as the same role. The copy can only repeat content
  that fullsend signed, in the place fullsend signed it for.
- **Comment and review replay.** A `comment.create` or `review.create`
  attestation binds the parent entity, not the new comment or review. Within
  the freshness window, someone who can comment on the same entity can post a
  copy that verifies. A review copy must also match the signed state and head
  commit. Receivers that keep state MAY reject a second object that carries an
  `attestation_id` they have already accepted.
- **Update replay.** A `comment.update` or `review.update` attestation binds
  the object, so it cannot be copied to another comment or review. Within the
  freshness window, someone who can edit that same object can restore content
  that an earlier signed update wrote, together with its carrier. The result
  can only repeat content that fullsend signed for that object. Receivers that
  keep state MAY reject an `attestation_id` they have already accepted.
- **Edits.** An edit is a new event. An attestation does not authenticate an
  edit by someone else. If an edit changes signed content, a later
  verification of the original create event fails with `digest-mismatch`. A
  fullsend writer that edits its own object signs the edit as an update.
- **Cross-repository trust is deferred.** An authorized workflow in repository
  A can sign content it posts to repository B. Receivers in B reject that
  attestation with `untrusted-repository`, because v1 consults only B's own
  trust configuration. A future ADR defines cross-repository trust.
- **Labels.** Label events keep their separate authorization path and never
  depend on an attestation.
- **Content safety.** A verified attestation authenticates the role, run, and
  content. It does not make the content safe, grant platform permissions, or
  identify the human or platform account that submitted it.

## Protocol boundaries

v1 deliberately leaves the following open. Each item is a boundary or gap in
the protocol, not a statement about any writer. Content in these areas carries
no v1 attestation, so a receiver handles it as an absent attestation or as an
event outside the [binding table](#binding-by-contribution-kind), according to
those sections.

- **GitLab and Forgejo run platforms.** v1 defines no OIDC issuer trust, token
  claim usage, or Fulcio certificate-extension mapping for `gitlab-ci` or
  `forgejo-actions`. Both names are reserved and rejected with
  `unsupported-version` (see [Run platforms](#run-platforms)). Until a later
  version defines them, no GitLab or Forgejo workflow can produce a v1
  attestation that a receiver accepts. The GitLab and Forgejo content profiles
  define only what a digest covers for content on those platforms.
- **Change-proposal creation and description updates.** v1 defines no profile
  or binding for creating a pull request or merge request, or for updating its
  title, description, or other fields. The semantics of binding such a write,
  including which fields a digest covers and how a change proposal's identity,
  branches, and draft state relate to the statement, are not defined. These
  writes are outside v1 scope. The `entity.create` and `entity.update` kinds
  apply only to the issue profiles.
- **Inline review comments.** v1 defines no profile or binding for comments
  anchored to a diff position, because their identity and position fields are
  not part of any v1 profile.
- **Bodyless approvals and other non-content events.** A write that carries no
  body, such as an approval without a review body, has nowhere to hold a
  carrier and no content to digest, so v1 cannot attest it. The same holds for
  non-content mutations such as labels, assignees, reactions, and comment
  minimizing, and for commit and ref events. These keep their separate
  authorization paths.
- **Host-side signing only.** v1 authenticates content that trusted host-side
  code writes and signs, outside the agent sandbox. It gives an agent running
  inside the sandbox no way to sign: the signing credentials never enter the
  sandbox, as [OIDC token and audience](#oidc-token-and-audience) requires. Any
  write that the agent makes directly with platform tools carries no
  attestation. This is a security boundary of the protocol, not a gap to close
  by letting the sandbox sign.
- **Cross-repository trust** is deferred, as described in
  [Replay and known limitations](#replay-and-known-limitations).

## Test vectors

- [Content-digest vectors](vectors/content-digest.json) give the input fields,
  the exact canonical bytes, and the SHA-256 digest for each platform
  representation. They cover GitHub comments, reviews, and issues; GitLab notes
  and issues; Forgejo comments; and Jira comments and issues in ADF. They
  include update kinds, and they pin each [canonicalization rule](#canonical-field-values):
  line endings, trailing whitespace, title trimming, ADF `localId` removal,
  mark ordering, empty and split text nodes, trailing empty paragraphs, and the
  absence of Unicode normalization. Pairs of different platform representations
  of the same content must produce the same digest.
- [Binding vectors](vectors/binding.json) give resolved object identity,
  event type, and statement binding members for verification steps 10 and 11.
  They cover the update binding: the object, the parent entity, the event type
  and the required contribution kind.
- [Carrier-extraction vectors](vectors/carrier-extraction.json) give raw
  bodies and Jira property values with the expected outcome. They cover CRLF
  bodies, carrier-only bodies, text after a carrier, quoted carriers, invalid
  base64, unknown versions, and conflicting carriers.

An oversized carrier is a body whose last line matches the v1 carrier pattern
with more than 32,000 base64 characters. It rejects with `oversized`. The
[outcomes table](#outcomes) is the decision vector set for verification.
Signed end-to-end bundles depend on short-lived certificates, so no vector
pins them.

## Compatibility

- Receivers reject an unknown carrier version, statement predicate version, or
  run platform. They never parse an unknown version partly.
- A new profile, contribution kind, or carrier is an additive change within v1
  only while v1 is provisional. After that, it needs a new version.
- The content digest and the statement are versioned separately, through the
  `protocol` member and the `predicateType`. Either can change without
  reusing the other's version.
