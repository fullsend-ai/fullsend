---
title: "101. Apply repos.yaml on merge under a mint installer role"
status: Accepted
relates_to:
  - agent-infrastructure
  - governance
  - security-threat-model
topics:
  - installation
  - repos
  - mint
  - upgrades
---

# 101. Apply repos.yaml on merge under a mint installer role

Date: 2026-12-03

## Status

Accepted

*Amended by [ADR 0184](0184-bind-installer-write-to-the-caller-and-the-manifest-push.md):
the reusable apply workflow also verifies the calling workflow, and that the
push changed `repos.yaml`, before it requests `installer`/`write`.*

<!-- ADRs are point-in-time records, but not fully frozen after acceptance.
     Minor annotations are welcome: cross-references to related ADRs, short
     notes linking to newer decisions, or clarifying remarks. However, do not
     substantially rewrite the Context, Decision, or Consequences sections. If
     the decision itself needs to change, write a new ADR that supersedes this
     one. For evolving design narrative, use docs/architecture.md. -->

> **Update (2026-12, #10343):** The `installer` levels cannot read every
> protection setting that this ADR verifies.
> [ADR 0113](0113-verify-installer-prerequisites-with-the-installers-own-bypass-status.md)
> names the actor and the credential for the ruleset check: the mint gates each
> `installer`/`write` issuance with an internal `installer`/`read` token that
> reads the `installer` App's own bypass status. The repository admin checks
> other bypass actors at bootstrap; later changes to their bypass access are an
> accepted risk.

## Context

[ADR 0057](0057-repos-management.md) makes `repos.yaml` the declared state of a
per-repository installation.
[ADR 0123](0123-tenant-configuration-from-repos-yaml.md) expects administrators
to keep that file in git. But a person must still run `fullsend repos install`
to apply the file, and that person must have admin rights on the repository.
Install writes repository variables and secrets before it commits the scaffold
(ordering from [#6122](https://github.com/fullsend-ai/fullsend/issues/6122)).
Only an admin can write variables and secrets.

Because of this, each first install, release upgrade and configuration change
waits for an admin. Few people have admin rights. On 2026-12-02, GitHub stopped
`pull_request_target` runs in public repositories
([ADR 0164](0164-run-the-shim-on-pull-request-for-same-repo-prs.md)). Fullsend
released a fix. But many repositories stayed broken until an admin ran install.
Contributors who offered the fix could not deliver it
([#10013](https://github.com/fullsend-ai/fullsend/issues/10013)).

Automation for this task must have a privileged token. This token must not
become a new secret in each repository.
[ADR 0029](0029-central-token-mint-secretless-fullsend.md) gives the direction:
App private keys are only in the mint. Workflows use OIDC to receive
short-lived tokens. The mint gives tokens only to workflows with an accepted
provenance. [ADR 0073](0073-named-mint-privilege-levels.md) gives each mint
role named privilege levels.

This ADR makes the merge of a reviewed change to `repos.yaml` the method to
install, upgrade and configure fullsend in a repository. This method does not
need a person with admin rights at that time. It does not keep an App private
key in the repository.

## Options

- **Keep the admin-run install.** This option adds no new privileged
  automation. But upgrades continue to wait for admins, and repositories
  continue to drift.
- **A dedicated install App with its private key in a deployment
  environment.** The org makes an App for install only. Its private key is an
  environment secret. The environment lets only the default branch deploy, so
  a workflow on another branch cannot read the key.
  `actions/create-github-app-token` then gives each repository a token for
  that repository only. One central manifest repository can apply its
  manifests to all the repositories that they list. A team uses this design
  today
  ([fullsend#10013](https://github.com/fullsend-ai/fullsend/issues/10013#issuecomment-7490990348)).
  It needs no change to the mint. But each org that adopts it must make and
  operate an App. A long-lived key that can write secrets and workflows is
  then in a repository, not only in the mint. A repository admin can change
  the branch policy of the environment, and the key then becomes available to
  other branches. This does not agree with ADR 0029.
- **A per-repository or per-org App with its private key in a repository
  secret.** This is the same as the option above, but without the
  environment. Any workflow on any branch can read a repository secret. Thus
  this option is weaker than the option above.
- **A hosted service that receives webhooks and applies changes.** The
  repository holds no key. But fullsend must operate and secure one more
  service. Actions already runs all other fullsend jobs.
- **A managed workflow that receives an `installer` token from the mint.** The
  keys stay in the mint. The workflow uses the provenance checks and privilege
  levels of the mint. Adopting repositories make no App and hold no key. It
  runs where fullsend runs now. But the mint must change first: today it
  cannot limit a level to one workflow, event and branch. A repository can
  apply only its own `repos.yaml`. A central manifest repository cannot apply
  to other repositories.

## Decision

We use a managed `repos.yaml` workflow. This workflow applies the manifest
after a merge, with a token from a new mint `installer` role. Thus a reviewed
merge changes the installation of a repository, not an admin on a local
computer.

We use the mint and not an install App with its key in an environment,
because then adopting repositories make no App and hold no key (ADR 0029).
The cost is a change to the mint, and no apply from a central manifest
repository to other repositories.

- **Managed workflow.** `repos install` adds a thin caller workflow next to the
  shim. The caller calls a reusable workflow in `fullsend-ai/fullsend` at the
  `fullsend_ref` of the repository. `fullsend_ref` must resolve to an immutable
  commit. GitHub resolves the `uses` reference when the job starts, so a moving
  branch or tag name can run a commit that no review approved. The workflow
  does these tasks:
  - On a pull request that changes `repos.yaml`, it runs
    `repos install --dry-run`. It writes the result in a comment. The result
    also shows missing prerequisites.
  - On a push to the default branch that changes `repos.yaml`, it runs
    `repos install`.
  - On a schedule, it runs `repos status`. When drift occurs, it opens one
    issue or updates that issue.
  - It uses a CLI that is verified to come from the same immutable commit as
    the reusable workflow. It gets that CLI in one of two ways. First, it
    installs a release asset, but only after it verifies that the asset was
    built from that commit. Second, it builds the CLI from source at that
    commit. For example, when `fullsend_ref` is a branch such as `main`, no
    release agrees with the commit, and the workflow builds from source. When
    it cannot get a verified CLI, the run stops before any write.
    - The shared fullsend action today checks only that a release tag points
      at the commit. It does not verify that the release asset was built from
      that commit. The managed workflow must add that verification, or build
      from source. A tag lookup alone does not satisfy this bullet.
    - A fall back to the latest release, or to a release of a different
      commit, does not satisfy this bullet. A vendored binary does not satisfy
      it either.
  - Apply and the two checks are in different reusable workflows. GitHub
    examines the permissions of each job in a called workflow, also of a job
    that does not run. If one reusable workflow holds all the jobs, each caller
    must give the permissions of all the jobs.
  - The status check has a concurrency group. Without it, two runs at the same
    time can open two drift issues.
  - Apply has a concurrency group of its own, one group per repository, with
    cancel-in-progress set to false. Only one apply runs at a time for a
    repository, and no run cancels a write in progress.
  - Before the first write of a run, apply re-reads the default branch and
    rejects a superseded snapshot of `repos.yaml`. When a newer commit already
    changed the file, the run stops, and the newer merge starts the next
    apply.
  - The job writes the dry-run comment and the drift issue with its own
    `GITHUB_TOKEN`. It does not use the mint token for these writes.
- **Installer role.** The mint adds an `installer` role with two levels. The
  `read` level is for dry runs and status checks. It has read access to
  Metadata, Contents, Pull requests, Variables and Secrets. It does not have
  the Workflows permission: GitHub Apps have that permission only at write.
  Contents read is sufficient to read the workflow files. The dry run and
  `repos status` examine which secrets the repository has. Without Secrets
  read access, both commands fail with an HTTP 403 error. This access shows
  the names and dates of secrets, not their values. The `write` level is
  for apply, with the Contents, Pull requests, Workflows, Variables and Secrets
  permissions. The mint gives `write` only to the reusable apply workflow from
  `fullsend-ai/fullsend`. That workflow must run on a push to the default
  branch. The token is only for the calling repository. When a manifest lists
  other repositories, this workflow does not apply the manifest to them.
  [ADR 0124](0124-criteria-for-adding-a-built-in-agent-role.md) gives agent
  roles no write access to control-plane scopes, for example workflows,
  secrets and variables. The `installer` role is not an agent role. It is an
  infrastructure role for the apply workflow, and an agent run cannot receive
  `installer`/`write` (see the next bullet). Thus the limit of ADR 0124 does
  not apply to it.
- **Bind `installer`/`write` to one workflow run.** Today the mint has one list
  of allowed workflow files for all roles. It does not read the event or the
  ref of a run. Thus any allowed workflow, on any event and any branch, can
  receive any role and level. The mint must add a policy for each role and
  level:
  - The policy names the workflow files that can receive the level, as full
    paths. For `installer`/`write`, this is only the reusable apply workflow.
  - The policy can limit the `event_name` claim. For `installer`/`write`, the
    event must be `push`.
  - The policy can require that the `ref` claim is the default branch of the
    calling repository. The OIDC token does not contain the default branch.
    Thus the mint reads it from the GitHub API with the role's App.
  - For `installer`/`write`, the policy resolves the reusable workflow to an
    immutable commit and rejects the issuance when the revision is unresolved,
    unapproved, or mutable. A branch or tag name in `fullsend_ref` authorizes
    only the commit that the repository reviewed, not a commit that arrives
    later.
  - Every `installer`/`write` issuance re-verifies the branch protection
    prerequisites of the calling repository before the mint releases the
    token. The check at enable time is a report; the check at issuance is a
    gate. When a protection rule is missing, unenforced, bypassable, or
    unverifiable, the mint rejects the issuance.
  - The `installer`/`write` policy is mandatory. When the policy is missing,
    empty, or malformed, or when the mint cannot validate a claim or resolve
    the default branch, the mint rejects the issuance or refuses to start.
    Only a configuration that names a role and level as a legacy role may
    omit a policy. Roles and levels on that legacy list keep the existing
    authorization.

  A deployment environment with a branch policy is not sufficient as the only
  check. GitHub makes an environment with no protection rules when a job names
  an environment that does not exist. An admin can also remove the branch
  policy. The OIDC token does not contain the protection rules or the branch
  policy of the environment. The mint can read them from the GitHub API, but
  that needs more permissions and API calls, and an admin can change them
  after the check. An environment check can be an added check.
- **No foreign grants for `installer`.** Today a repository can let another
  repository receive tokens for it. It lists that repository in a
  `FULLSEND_FOREIGN_<ROLE>_REPOS` variable
  ([ADR 0083](0083-repo-level-foreign-allow-list.md)). An org can do the same
  with an org variable of that name
  ([ADR 0060](0060-cross-org-mint-authorization-via-org-variables.md)). The
  mint must not use these grants for the `installer` role.
  Thus a request for a repository that is not the calling repository always
  fails. A merge in one repository cannot change the installation of a
  different repository.
- **The merge of `repos.yaml` is privileged.** `repos install` adds a code
  owners entry for `repos.yaml` and for the managed workflow files. A code
  owners entry alone does not enforce an approval, and it does not block a
  direct push. Privileged apply is conditional on an enforcing branch
  protection rule or ruleset that an administrator of the repository
  establishes. The rule requires an approval from a code owner for each
  change to `repos.yaml`, to the managed caller workflows and to the code
  owners file, and it blocks direct pushes and bypasses. The rule also
  dismisses stale approvals when a change adds new commits: a classic rule
  sets `dismiss_stale_reviews`, and a ruleset sets its dismiss-stale-approvals
  option. An approval of one commit then does not authorize the next commit.
  `repos install` verifies these prerequisites and refuses to enable
  privileged apply when one of them is missing. Pull requests from forks do
  not get a dry run.
  GitHub gives no OIDC token to a `pull_request` run from a fork, thus the
  run cannot get a token from the mint. The managed workflow skips the dry
  run when the head repository of the pull request is not the repository.
  Without this check, the job fails and the pull request shows a failed
  check with no reason that a reviewer can read.
- **Preset content is inside the approval boundary.** Apply resolves a
  `config_base` preset only from sources that the repository review covers. A
  remote preset must be digest-pinned, and apply verifies the digest before
  any privileged write. A local preset must come from the reviewed checkout,
  under the same code owners rule and branch protection as `repos.yaml`. When
  a preset fetch fails, or when the digest does not match, apply fails closed
  with an error that a person can read. It does not retry by itself; a new
  merge of `repos.yaml` starts the next apply.
- **The ruleset also stops the installer token.** Without the ruleset, the
  `installer`/`write` token can merge a pull request with no review, also its
  own pull request, and it can push to the default branch. A push with an App
  token starts workflows. Thus the token could change `repos.yaml` and start
  an apply of its own change. The `installer` App must not be in the bypass
  list of the rule. The `installer` levels do not have the Administration
  permission. Thus the token cannot delete the rule, and install cannot make
  it. The token cannot verify the bypass list by itself. GitHub hides the
  bypass actors of a ruleset from a caller without ruleset write access, so a
  read cannot tell an empty list from a hidden one. A trusted verifier outside
  the installer job checks the effective bypass state, also the org and
  enterprise inherited rules, from a context that can read them. The
  `installer` token keeps no ruleset write permission. The verifier repeats
  this check for every issuance of the `installer`/`write` token, and apply
  fails closed when the verifier cannot establish the state. The dry run and
  `repos status` report the rule; apply does not run without it.
- **Install does not write to the default branch.** Sometimes apply must change
  `repos.yaml` itself, for example `fullsend_ref` or generated defaults. Then
  apply opens a pull request with that change. It does not push the change.
  With the ruleset, the token also cannot push or merge the change. Thus
  apply cannot start itself again, and a person reviews each manifest change.
  Before apply opens the write-back pull request, it reconciles the change
  against the current default branch, so the pull request shows the change
  against the latest state of the repository.
- **The write-back pull request is necessary.** On a first install, install
  writes `fullsend_ref`, `config.trace_context` and generated defaults into
  `repos.yaml`. `trace_context` records the trace signing key that install
  put in the repository secrets. `repos install` changes only the local file.
  It does not open a pull request. Thus the workflow must commit the changed
  `repos.yaml` to a branch and open the pull request. Until a person merges
  that pull request, each apply of the repository fails before it writes:
  `repos.yaml` then has no `trace_context` for the key that the repository
  holds. The workflow must not discard the changed file when the pull request
  fails. It keeps the file as a run artifact, so that a person can open the
  pull request by hand.
- **The write-back pull request shows each changed value.** When install
  changes `repos.yaml`, it writes the full file again. It removes the comments,
  changes the indentation and adds a generated header. Thus the diff shows each
  line as changed, and a reviewer cannot easily find the values that install
  added. The workflow must list in the pull request description each key that
  install added, changed or removed, with the old value and the new value. It
  compares the two files as data, not as text. `repos install` should edit the
  file in place and keep the comments and the format. Until it does, the
  description is the record of the change.
- **Secrets are not in git.** The workflow writes only secret values that it
  can calculate or that it already has. Install makes one credential: on a
  first install, it makes the trace signing key pair, puts the private key
  in the `FULLSEND_TRACE_SIGNING_KEY` secret and writes `trace_context` into
  `repos.yaml` (see the write-back pull request). The workflow does not make
  other credentials, for example the inference key or a cloud credential. The
  dry run and `repos status` show the missing secrets that install cannot
  make. An admin supplies each of them one time. Apply does not need the
  inference key. When the secret exists, install uses it again and does not
  change it.
- **Declare each value that the check must protect.** `repos status` compares
  the repository only with the values that `repos.yaml` declares. When
  `repos.yaml` does not declare a value, status does not show a manual change
  to it. For example, status does not show a change to `FULLSEND_APP_SET` when
  the entry has no `app_set`. A repository that must keep its App set declares
  `app_set` in `repos.yaml`.

Admins can continue to run `repos install` directly. The scheduled status check
then shows each difference from `repos.yaml`.

## Forge scope

- **GitHub:** This ADR decides GitHub.
- **GitLab:** The same lifecycle applies through merge request pipelines,
  default-branch pipelines and pipeline schedules. GitLab CI cannot receive
  tokens from the mint now. Thus the identity is an `installer` role in the
  GitLab role-credential registry. This role is a project access token with the
  Maintainer role. A protected, masked variable holds the token. The rotation
  of this token without an admin is an open question. A subsequent decision
  will close it.
- **Forgejo:** This ADR does not decide Forgejo. An operator continues to apply
  Forgejo installations with `repos install`. A subsequent decision will examine
  Forgejo Actions with the same workflow.

## Consequences

- A release upgrade or a configuration change goes into effect in a repository
  when a person merges a pull request. Thus maintainers and onboarding teams
  can deliver urgent fixes in a pull request.
- The mint holds a role that can write secrets and workflows. Some orgs do not
  accept this on a shared mint. These orgs must operate a self-managed mint, as
  ADR 0029 already lets them do.
- Each repository must install the `installer` App. An admin does this one
  time. The repository must also keep an enforcing branch protection rule and
  a code owners rule for `repos.yaml`, for the managed workflow files and for
  the code owners file. Privileged apply stays disabled until these
  prerequisites are in place.
  Experiment 0033 found that a code owners rule without a ruleset does not
  stop the `installer` App: the App merged pull requests with no review and
  pushed to the default branch. With a ruleset that requires code owner
  review, each of these attempts failed.
- Apply with an App token has two dependencies: a sign-off identity
  ([#8514](https://github.com/fullsend-ai/fullsend/issues/8514)) and
  organization-level inference secrets
  ([#9959](https://github.com/fullsend-ai/fullsend/issues/9959)).
- An operator must continue to apply a multi-repository manifest to the
  repositories other than the repository that holds the manifest. A foreign
  grant cannot change this, because the mint refuses foreign grants for the
  `installer` role.
- The mint must change before this workflow can operate. It must bind a role
  and level to workflow files, events and the default branch. It must also
  refuse foreign grants for one role. Experiment 0033 in
  `fullsend-ai/experiments` found that the mint today gives `installer`/`write`
  to other workflows, on pull requests and other branches, and to other
  repositories through a foreign grant.
- Each `installer`/`write` request costs four more GitHub API calls: an
  installation lookup, a `metadata: read` token, a repository read and the
  `installer` token. Apply runs only after a merge, so the cost is small.
- A first install takes two merges: the change that adds `repos.yaml`, and
  then the write-back pull request from apply. Between the two merges, an
  apply of the repository fails. Experiment 0033 found this: the second apply
  refused the repository until a person restored `trace_context` in
  `repos.yaml`. A person can restore it from the `.fullsend/config.yaml` of
  the scaffold pull request.
- The write-back pull request does not start a loop. Experiment 0033 merged a
  write-back pull request, and the next apply did not change `repos.yaml`.
  Install writes the file only when it changes an entry. Thus the date in the
  generated header does not cause a change on each apply.
- Until `repos install` keeps comments and format, each write-back pull
  request removes the comments that a team wrote in `repos.yaml`. A team must
  put such notes in the pull request, not in the file.
