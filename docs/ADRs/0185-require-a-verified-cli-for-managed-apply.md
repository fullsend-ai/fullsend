---
title: "185. Require a verified CLI for managed apply"
status: Accepted
relates_to:
  - agent-infrastructure
  - governance
  - security-threat-model
topics:
  - installation
  - repos
  - upgrades
---

# 185. Require a verified CLI for managed apply

Date: 2026-12-24

Amends: [ADR 0101](0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)

## Status

Accepted

<!-- ADRs are point-in-time records, but not fully frozen after acceptance.
     Minor annotations are welcome: cross-references to related ADRs, short
     notes linking to newer decisions, or clarifying remarks. However, do not
     substantially rewrite the Context, Decision, or Consequences sections. If
     the decision itself needs to change, write a new ADR that supersedes this
     one. For evolving design narrative, use docs/architecture.md. -->

## Context

[ADR 0101](0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md) says
that the managed workflow "installs the CLI release that agrees with
`fullsend_ref`, and it verifies the CLI asset against the same immutable
commit". Fleet installs pin `fullsend_ref` to a branch such as `main`, and no
release agrees with a branch. So the ADR does not say which CLI apply uses
(#10383).

A branch does not exclude a release. A branch such as `main` can resolve to a
commit that has a release. A release tag that points at the commit is still not
proof that the release asset was built from that commit.

Two commits take part in an apply, and this ADR keeps them apart:

- The target repository's triggering commit. Apply reads `repos.yaml` from this
  commit, as [ADR 0184](0184-bind-installer-write-to-the-caller-and-the-manifest-push.md)
  requires.
- The immutable upstream commit of the trusted reusable apply workflow. This is
  the commit to which ADR 0101 resolves `fullsend_ref`. The CLI must come from
  this commit.

The shared fullsend action currently checks only which commit the release tag
points to. It maps a commit to a release tag, and it downloads that release's
asset. It does not verify that the asset was built from that commit. When a
release tag matches the input commit, the action uses that tag as the source
ref if the release lookup returns 404. When no tag matches, the action falls
back to a source build and uses the commit SHA as the source ref. A tag is a
name that can differ from the commit, so in either case managed apply must
build from the exact upstream workflow commit. The reusable workflows pass the
commit of the running workflow as the version of the action (read at commit
`6f45a43bd98679229f5f77284fd14f3d69d18fce`).

This ADR aims to say which CLI managed apply must use.

## Decision

The CLI that managed apply runs must come from the immutable upstream commit of
the trusted reusable apply workflow. The CLI does not depend on the target
repository's triggering commit, which supplies only the `repos.yaml` that apply
reads.

The managed apply workflow gets that CLI in one of two ways, in this order:

1. **A release asset, only when it is verified.** The workflow may install a
   release asset only after it verifies that the asset was built from that exact
   upstream commit. A tag lookup alone is not sufficient: a tag that points at
   the commit does not show that the asset was built from it. The workflow must
   add this verification, or it must not use the release asset.

   Fullsend already signs release checksums with Sigstore. The self-update
   verifier in `internal/selfupdate/verify.go` checks that signature against
   the release workflow identity and the release tag. Managed apply can reuse
   that verification as part of establishing provenance. It must still verify
   that the asset was built from the exact upstream workflow commit.
2. **A build from source at that commit.** When no release asset is verified,
   the workflow builds the CLI from source at that commit. For example, when
   `fullsend_ref` is a branch such as `main`, the workflow can resolve it to a
   commit that has a release. It then uses the release asset only when the
   verification of rule 1 succeeds. Otherwise, it builds from source.

When neither way gives a verified CLI, the run stops before any write.

These do not satisfy this requirement:

- A fall back to the latest release.
- A fall back to a CLI of another commit.
- Any vendored binary, verified or not.

The decision about `repos.yaml` is unchanged. Apply still reads it from the
target repository's triggering commit under ADR 0184, and the "`fullsend_ref`
must resolve to an immutable commit" rule of ADR 0101 is unchanged.

## Forge scope

- **GitHub:** This ADR decides GitHub. The managed apply workflow, the reusable
  workflow commit (`job.workflow_sha`) and the shared fullsend action are
  GitHub concepts.
- **GitLab:** This ADR does not decide GitLab. ADR 0101 describes the GitLab
  apply lifecycle through pipelines, and a subsequent decision will say which
  CLI a GitLab apply pipeline uses.
- **Forgejo:** This ADR does not decide Forgejo. ADR 0101 does not decide it
  either, and an operator continues to apply Forgejo installations with
  `repos install`.

## Consequences

- A branch-pinned fleet install keeps working. The workflow builds the CLI from
  source at the commit that the branch resolves to, unless it can verify a
  release asset for that commit.
- The workflow does not run a CLI that is only named after the commit. A
  release asset that cannot be tied to the exact commit is not used.
- The shared fullsend action does not meet this requirement yet, because it
  checks only which commit the release tag points to. A later change to the
  action or to the managed workflow must add the verification of the asset, or
  must build from source. This ADR is a decision only, and it changes no action
  or workflow.
- A run that gets no verified CLI makes no write.
- A vendored binary is not an option, so the CLI that apply runs has a source
  in the reviewed upstream commit.
