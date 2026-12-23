---
title: "184. Bind installer/write to the caller and the manifest push"
status: Accepted
relates_to:
  - agent-infrastructure
  - governance
  - security-threat-model
topics:
  - installation
  - repos
  - mint
---

# 184. Bind installer/write to the caller and the manifest push

Date: 2026-12-23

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

[ADR 0101](0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)
binds the `installer`/`write` token to the reusable apply workflow, the `push`
event and the default branch. It does not check the workflow that calls the
reusable workflow, and it does not check that the push changed `repos.yaml`.
Another workflow in the calling repository can call the reusable apply
workflow on a push to the default branch, also on a push that did not change
the manifest (#10379).

Today the mint parses only the `job_workflow_ref` claim among the
workflow-identity claims (`internal/mintcore/claims.go` and
`ValidateWorkflowRef` in `internal/mintcore/oidc_verify.go`, read at commit
`6f45a43bd98679229f5f77284fd14f3d69d18fce`). It does not check the calling
workflow.

This ADR aims to add the missing caller check and the manifest-change check
to the `installer`/`write` policy of ADR 0101.

## Decision

We add two rules to the "Bind `installer`/`write` to one workflow run" policy
of ADR 0101, so that only the managed caller can start an apply, and only for
a push that changed `repos.yaml`.

1. **The mint checks the caller.** For `installer`/`write`, the `workflow_ref`
   claim must name the managed caller file of the calling repository at the
   default branch ref, and the `workflow_sha` claim must be equal to the `sha`
   claim. The mint compares the repository owner and name case-insensitively.
   It requires an exact, case-sensitive match for the full repository-relative
   workflow path and for the full default-branch ref. A comparison of the
   basename alone, or a case-insensitive (`EqualFold`) comparison of the path,
   is not sufficient. A check of the reusable workflow alone is not
   sufficient either. When the
   `workflow_ref` or `workflow_sha` claim is missing, or when it names a
   different workflow or commit, the mint rejects the issuance. This is part
   of the mandatory policy of ADR 0101: a claim that the mint cannot validate
   is a rejection.
2. **The apply workflow verifies the manifest change.** The claims do not show
   which files a push changed. Thus the reusable apply workflow verifies the
   change before it requests the `installer`/`write` token. It takes the
   `before` and `after` commits of the push from the event, not from caller
   inputs. When the push did not change `repos.yaml`, or when the workflow
   cannot compare the two commits, the run stops without a token. The
   workflow then checks out the exact triggering commit (the `sha` claim), not
   a branch head that it resolves again, and applies only that commit. When
   the checked-out commit is not the triggering commit, the run stops. The
   superseded-snapshot check of ADR 0101 then compares this commit with the
   current default branch.

`workflow_dispatch` and `schedule` events stay rejected for
`installer`/`write` under the `push`-only event rule of ADR 0101.

### Bootstrap prerequisite: the caller must be present at the first manifest push

GitHub reads the workflow files from the pushed commit. For the first push to
the default branch that changes `repos.yaml` to trigger an apply, the managed
caller must already be on the default branch, or must arrive in the same push.
When a fresh repository merges only `repos.yaml` without the managed caller, no
apply starts and no write-back pull request is opened (#10381).

### Why `workflow_sha` should equal `sha` here

The GitHub documentation for OIDC claims describes `sha` as the commit of the
event that triggered the run, `workflow_ref` as the ref path of the workflow
that GitHub started, and `workflow_sha` as the commit of that workflow file.
It describes `job_workflow_ref` and `job_workflow_sha` as the reusable
workflow that the job runs. See the OIDC reference
([GHES 3.15, About security hardening with OpenID Connect](https://docs.github.com/en/enterprise-server@3.15/actions/security-for-github-actions/security-hardening-your-deployments/about-security-hardening-with-openid-connect))
and the `github.workflow_ref` and `github.workflow_sha` context properties
([GHES 3.15, Contexts reference](https://docs.github.com/en/enterprise-server@3.15/actions/reference/contexts-reference)).

A `push` run starts the workflow files as they are at the pushed commit, and
that commit is also the `sha` of the event. For a push to the default branch,
the managed caller file that starts the run is thus at the same commit as the
event, and `workflow_sha` equals `sha`. The caller check rejects a different
workflow file. The push-only event check rejects pull-request and scheduled
runs for `installer`/`write`. When the `workflow_sha` claim names a
different commit than `sha`, the caller is not the file at the triggering
commit, and the mint rejects it. The two checks together reject a call from
any other workflow, and a call whose caller file is not the file at the
triggering commit.

### Open check: claim values from a real run

The sources above state the claim definitions. They do not show the claim
values that GitHub puts in the token for a reusable-workflow call on a
default-branch push, and this authoring environment could not open the
linked pages. Before the mint change merges, a sandbox check must confirm the
equality on a real run of the managed caller on a default-branch push to a
test repository. The check needs the decoded claim values of the OIDC token
of that run, with the signature and the repository and organization names
redacted:

- `sha`, `ref`, `event_name`
- `workflow_ref` and `workflow_sha`
- `job_workflow_ref` and `job_workflow_sha`
- `repository`, as a placeholder that shows it is the calling repository, not
  the upstream repository

The check passes when `workflow_sha` equals `sha`, `workflow_ref` names the
managed caller file at the default branch ref, and `job_workflow_ref` names
the reusable apply workflow. When `workflow_sha` does not equal `sha`, the
rule changes before the mint implements it, and this ADR needs an update.

## Forge scope

GitHub only. The OIDC claims, the reusable workflow and the mint `installer`
role of ADR 0101 are GitHub concepts. ADR 0101 leaves GitLab and Forgejo
open, and this ADR does the same.

## Consequences

- The mint gives `installer`/`write` only when the managed caller of the
  calling repository calls the reusable apply workflow. A different workflow
  in the repository cannot start an apply.
- A push that did not change `repos.yaml` cannot start an apply, also from
  the managed caller.
- Apply works on the exact triggering commit. A branch head that moved after
  the push cannot change what apply writes.
- The mint must change before this workflow can operate. It must also parse
  and validate the `workflow_ref` and `workflow_sha` claims, which it does not
  do today.
- The first install of a fresh repository follows the bootstrap prerequisite
  above. The bootstrap pull request includes `repos.yaml`, the managed
  caller and the generated `CODEOWNERS` block, so that the caller arrives in the
  same push as the manifest. The order is explicit. The bootstrap pull request
  merges before the installer App has access to the repository. Its merge
  triggers the workflow, and that first run receives no `installer`/`write`
  token and makes no privileged writes. The repo admin then verifies the merged
  `code_owners`, the generated `CODEOWNERS` block, and the applicable ruleset
  bypass lists. Only then does the org admin grant the App access to that
  repository. After access is granted, the re-run must pass the mint checks of
  rule 1 before apply can open the separate write-back pull request. See
  [#10708](https://github.com/fullsend-ai/fullsend/issues/10708) for the full
  bootstrap procedure.
- Acceptance test: a re-run of the apply workflow of the original merge, the
  push that changed `repos.yaml`, still gets its token only when all issuance
  checks pass again, including the caller identity, the repository scope, and
  the current protections. The token request carries the same `sha` and
  `workflow_sha` as the first run, and the run stops at the
  superseded-snapshot check when a newer commit has changed `repos.yaml`
  since. The negative cases need tests as well: a call from a
  different workflow, a push that did not change `repos.yaml`, and a missing
  or mismatched `workflow_ref` or `workflow_sha` claim must all fail without a
  token.
