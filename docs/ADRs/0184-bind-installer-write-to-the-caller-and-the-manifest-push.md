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
`6f45a43bd98679229f5f77284fd14f3d69d18fce`). It authenticates the reusable
workflow and does not check the calling workflow.

This ADR aims to add the missing caller check and the manifest-change check
to the apply of ADR 0101, and to decide where each check runs.

## Decision

We add two rules to the apply of ADR 0101, so that only the managed caller can
start an apply, and only for a push that changed `repos.yaml`. The trusted
reusable apply workflow enforces both rules, before it requests the
`installer`/`write` token.

The mint does not check the caller. It authenticates the reusable apply
workflow at its reviewed immutable revision (the `job_workflow_ref` claim, as
ADR 0101 requires), and it enforces the existing repository, `push` event and
default-branch restrictions of ADR 0101. The mint needs no allowlist of caller
workflows, and this ADR adds no claim check to the mint.

1. **The reusable workflow checks the caller.** Before it requests
   `installer`/`write`, the reusable apply workflow verifies the managed
   caller with the run data that GitHub provides (the `workflow_ref`,
   `workflow_sha`, `sha`, `repository` and `ref` values of the run), not with
   caller inputs. The `workflow_ref` value must name the managed caller file of
   the calling repository at the default branch ref, and the `workflow_sha`
   value must be equal to the `sha` value. The workflow compares the
   repository owner and name case-insensitively. It requires an exact,
   case-sensitive match for the full repository-relative workflow path and for
   the full default-branch ref. A comparison of the basename alone, or a
   case-insensitive (`EqualFold`) comparison of the path, is not sufficient. A
   check of the reusable workflow alone is not sufficient either. When the
   `workflow_ref` or `workflow_sha` value is missing, or when it names a
   different workflow or commit, the run stops before the token request.
2. **The reusable workflow verifies the manifest change.** The run data does
   not show which files a push changed. Thus the reusable apply workflow
   verifies the change before it requests the `installer`/`write` token. It
   takes the `before` and `after` commits of the push from the push event, not
   from caller inputs. When the push did not change `repos.yaml`, or when the
   workflow cannot compare the two commits, the run stops without a token. The
   workflow then checks out the exact triggering commit (the `sha` value), not
   a branch head that it resolves again, and applies only that commit. When
   the checked-out commit is not the triggering commit, the run stops. The
   superseded-snapshot check of ADR 0101 then compares this commit with the
   current default branch.

`workflow_dispatch` and `schedule` events stay rejected for
`installer`/`write` under the `push`-only event rule of ADR 0101.

### Why the reusable workflow checks the caller

The mint already authenticates the reusable apply workflow at an immutable
reviewed revision. A caller cannot change what that workflow does, and the
caller cannot change the run data that GitHub provides to it. So the
reusable workflow is a trusted place to verify the caller, and the mint does
not need to know which caller workflows are managed. A check in the mint would
need an allowlist of caller workflows to maintain there. The reusable workflow
already makes the manifest-change check of rule 2, so both checks sit in one
place, before the token request.

The check stays small: a fixed set of comparisons against the run data. A
design that needs many more checks of the caller would be a sign of a
problem, and this ADR does not add them.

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
workflow that the job runs. The `github.workflow_ref` and `github.workflow_sha`
context properties give the same values to the steps of the run. See the OIDC
reference
([GHES 3.15, About security hardening with OpenID Connect](https://docs.github.com/en/enterprise-server@3.15/actions/security-for-github-actions/security-hardening-your-deployments/about-security-hardening-with-openid-connect))
and the context properties
([GHES 3.15, Contexts reference](https://docs.github.com/en/enterprise-server@3.15/actions/reference/contexts-reference)).

A `push` run starts the workflow files as they are at the pushed commit, and
that commit is also the `sha` of the event. For a push to the default branch,
the managed caller file that starts the run is thus at the same commit as the
event, and `workflow_sha` equals `sha`. The caller check rejects a different
workflow file. The push-only event check rejects pull-request and scheduled
runs for `installer`/`write`. When the `workflow_sha` value names a
different commit than `sha`, the caller is not the file at the triggering
commit, and the reusable workflow stops. The two checks together reject a call
from any other workflow, and a call whose caller file is not the file at the
triggering commit.

### Open check: caller identity from a real run

The sources above state the definitions. They do not show the values that the
reusable workflow sees for a call from the managed caller on a default-branch
push, and this authoring environment could not open the linked pages. Before
the apply workflow change merges, a sandbox check must confirm the equality
on real runs of the managed caller in a test repository: on a default-branch
push that changed `repos.yaml`, and on a re-run of the workflow of that same
push. The check needs the values that the reusable workflow sees, and the
decoded claim values of the OIDC token of the run, with the signature and the
repository and organization names redacted:

- `sha`, `ref`, `event_name`
- `workflow_ref` and `workflow_sha`
- `job_workflow_ref` and `job_workflow_sha`
- `repository`, as a placeholder that shows it is the calling repository, not
  the upstream repository

The check passes when, on both runs, the reusable workflow sees `workflow_sha`
equal to `sha` and `workflow_ref` naming the managed caller file at the default
branch ref, and `job_workflow_ref` names the reusable apply workflow. When the
reusable workflow does not see the expected caller identity, the rule changes
before it is implemented, and this ADR needs an update.

## Forge scope

GitHub only. The OIDC claims, the reusable workflow and the mint `installer`
role of ADR 0101 are GitHub concepts. ADR 0101 leaves GitLab and Forgejo
open, and this ADR does the same.

## Consequences

- The reusable apply workflow requests the `installer`/`write` token only when
  the managed caller of the calling repository started the run. A different
  workflow in the repository can call the reusable workflow, and that run
  stops before any `installer`/`write` request.
- A push that did not change `repos.yaml` cannot start an apply, also from
  the managed caller.
- Apply works on the exact triggering commit. A branch head that moved after
  the push cannot change what apply writes.
- The mint does not change for the caller check, and it keeps no allowlist of
  caller workflows. The reusable apply workflow must add the caller check and
  the manifest-change check, which it does not do today.
- The first install of a fresh repository follows the bootstrap prerequisite
  above. The bootstrap pull request includes `repos.yaml`, the managed
  caller and the generated `CODEOWNERS` block, so that the caller arrives in the
  same push as the manifest. The order is explicit. The bootstrap pull request
  merges before the installer App has access to the repository. Its merge
  triggers the workflow, and that first run receives no `installer`/`write`
  token and makes no privileged writes. The repo admin then verifies the merged
  `code_owners`, the generated `CODEOWNERS` block, and the applicable ruleset
  bypass lists. Only then does the org admin grant the App access to that
  repository. After access is granted, the re-run must pass the caller check
  of rule 1 and the mint checks before apply can open the separate write-back
  pull request. See
  [#10708](https://github.com/fullsend-ai/fullsend/issues/10708) for the full
  bootstrap procedure.
- Acceptance test: a re-run of the apply workflow of the original merge, the
  push that changed `repos.yaml`, still gets its token only when all issuance
  checks pass again, including the caller identity, the repository scope, and
  the current protections. The reusable workflow sees the expected caller
  identity on both the first run and the re-run: the same `sha` and
  `workflow_sha`, and the managed caller at the default branch ref. The run
  stops at the superseded-snapshot check when a newer commit has changed
  `repos.yaml` since. These checks run on a real GitHub push and a real re-run
  of the original merge.
- Negative acceptance tests: on an otherwise valid default-branch push that
  changed `repos.yaml`, invoking apply from a different caller workflow must
  stop before any `installer`/`write` request. A push that did not change
  `repos.yaml`, and a missing or mismatched `workflow_ref` or `workflow_sha`
  value, must also fail without a token.
