---
title: "180. Bind role attestations to the parent identity on create"
status: Accepted
relates_to:
  - agent-architecture
  - security-threat-model
topics:
  - authorization
  - identity
  - signatures
  - comments
  - jira
  - pull-requests
---

# 180. Bind role attestations to the parent identity on create

Date: 2026-12-16

## Status

Accepted

Supersedes the create-event rule in [ADR 0168][adr-0168]: its requirement that
the writer attach an object-bound attestation after creation and cause a
follow-up event or dispatch. The rest of ADR 0168 stands.

## Context

[ADR 0168][adr-0168] authenticates Fullsend contributions with role
attestations bound to a stable source identity. For a comment, review, or new
entity, the platform assigns the object's identity only after it accepts the
create request, so a signature in that request cannot contain it. ADR 0168
therefore treated the create event as unauthenticated: the writer had to wait,
attach an object-bound attestation in a second write, and cause a follow-up
event or dispatch, enqueuing one from trusted host-side code when the source
emitted none.

That needs a second platform write for every contribution. Not every platform
emits an event for that write. The contribution also stays unauthenticated
until the write succeeds. The protocol work for the
[role attestation v1 specification](../normative/role-attestation/v1/README.md)
and its planning issue ([#10463](https://github.com/fullsend-ai/fullsend/issues/10463))
instead call for the attestation to travel in the original request with no
second write.

This ADR aims to authenticate create events directly while keeping each
attestation bound to the most specific identity that exists at write time.

## Decision

We bind a create-event attestation to the identity that exists before the
request, to authenticate the create event without a second write.

The writer signs the original create request. The attestation binds to the
parent entity for a comment or review, and to the container for a new entity.
The receiver authenticates the create event from that attestation and
dispatches on the verified role; it waits for no follow-up event, and the
writer makes no extra platform write solely to attach the newly assigned
object ID. Updates to an existing object still bind to that object's identity.

The signed role, content, and place still limit what a replayed copy can
claim. We accept the replay limits this creates; the specification documents
them under [Replay and known limitations](../normative/role-attestation/v1/README.md#replay-and-known-limitations).

## Forge scope

Forge-neutral. The rule applies to every source the v1 specification covers:
GitHub, GitLab, Forgejo, and Jira. Each platform assigns object IDs at create
time, so the same binding applies to all of them.

## Consequences

- Create events dispatch on a verified role in the same request, with no
  window where the contribution exists unauthenticated.
- Each contribution costs one platform write, and the design does not depend
  on a platform emitting an event for a second write.
- A replayed create attestation can be reposted in the same parent or
  container, so the signed content and place are the limit on what it claims.
- Receivers need no follow-up dispatch or enqueue path for create events.

[adr-0168]: 0168-authenticate-fullsend-contributions-with-role-signatures.md
