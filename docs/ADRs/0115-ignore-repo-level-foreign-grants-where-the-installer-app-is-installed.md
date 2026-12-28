---
title: "115. Ignore repo-level foreign grants where the installer App is installed"
status: Accepted
relates_to:
  - agent-infrastructure
  - security-threat-model
topics:
  - mint
  - installation
  - least-privilege
  - cross-org
---

# 115. Ignore repo-level foreign grants where the installer App is installed

Date: 2026-12-28

Amends: [ADR 0101](0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)
and [ADR 0083](0083-repo-level-foreign-allow-list.md)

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
gives the `installer`/`write` token the Variables permission, so that apply can
write the repository variables of an install.
[ADR 0083](0083-repo-level-foreign-allow-list.md) lets a repository variable,
`FULLSEND_FOREIGN_<ROLE>_REPOS`, authorize another repository to receive tokens
of that role for the repository. ADR 0101 stops the mint from honoring foreign
grants for the `installer` role itself. It does not stop an `installer`/`write`
token from writing the grant variable of another role, for example
`FULLSEND_FOREIGN_CODER_REPOS`. A token that is misused during one apply could
then let a repository of its choice receive `coder` tokens for this repository.
The grant stays after the token expires, and the mint honors it on each later
request (#10380).

The org-level grant of
[ADR 0060](0060-cross-org-mint-authorization-via-org-variables.md) does not
have this problem: it is an org variable, and no `installer` level has an org
permission. `repos install` writes no `FULLSEND_FOREIGN_*` variable, so apply
does not need to write one.

This ADR aims to stop an `installer` token from leaving behind a foreign grant,
for any role, that outlives the token.

## Options

- **An authorization source that the installer cannot write.** Repo-scoped
  grants move to a source that an `installer` token cannot reach, for example
  the mint configuration, an org-level policy that names each repository, or a
  reviewed file on the default branch. Repo-scoped grants stay available on
  every repository. But fullsend must define, read and migrate to a new source,
  and each candidate source has its own owner and review question. ADR 0083
  chose the repository variable so that a repository admin can manage a grant
  without org rights.
- **Apply refuses to write `FULLSEND_FOREIGN_*` variables.** The reusable apply
  workflow checks each variable that it writes. This needs no mint change. But
  the check runs in the job that holds the token, which is the job that this
  ADR does not trust, so it does not stop a misused token.
- **The mint ignores repo-level grants where an `installer` token can write
  variables.** The mint does not honor the repository variable when its
  `installer` App is installed on the target repository. The mint can observe
  this condition itself, and no new source is needed. But repositories with
  the `installer` App lose repo-scoped foreign grants and intra-org cross-repo
  grants.

## Decision

We make the mint ignore repo-level `FULLSEND_FOREIGN_<ROLE>_REPOS` grants on
each repository where the mint's `installer` App is installed, so that a
variable that an `installer` token can write never authorizes a token.

- The rule applies to every role, and to both uses of the repo-level grant in
  ADR 0083: a cross-org request for specific repositories, and an intra-org
  request from a per-repo caller for other repositories. Before the mint
  honors the variable of a target repository, it checks whether its
  `installer` App has an installation that covers that repository. When it
  does, the mint treats the grant as absent. A request for the calling
  repository itself needs no foreign grant and does not change.
- The condition is the installation of the `installer` App, not whether
  privileged apply is enabled. Each `installer`/`write` token needs that
  installation, so the rule covers each repository under privileged apply. The
  mint cannot read whether privileged apply is enabled, but it can read the
  installation. A repository that installs the App before it enables
  privileged apply is also covered.
- The check fails closed. When the mint cannot tell whether its `installer`
  App is installed, it treats the grant as absent. The mint may cache an
  "App installed" result for the same time as the foreign-grant cache. A
  cached "App not installed" result must not let the mint keep honoring a
  grant after the App gains access to the repository. The mint therefore does
  not rely on a cached "not installed" result when it honors a grant: it
  confirms the result with a fresh installation lookup first, or it does not
  cache that result.
- The mint checks only its own `installer` App. When the mint has no
  `installer` role configured, it issues no `installer` token, and the rule
  does not apply. This also holds when an admin removes or replaces the
  `installer` role with `mint remove-role installer` while the App is still
  installed on a repository: the repo-level grants of that repository then take
  effect again.
- Org-level grants (ADR 0060) do not change. They still authorize only
  installation-wide requests, as ADR 0083 decided, and an `installer` token
  cannot write them.

A repository that needs a repo-scoped foreign grant keeps the grant only when
it does not install the `installer` App. A later ADR can add an authorization
source that the installer cannot write, if repositories need both.

## Forge scope

- **GitHub:** This ADR decides GitHub. Foreign grants, repository variables and
  the mint `installer` role are GitHub concepts.
- **GitLab:** Not affected. GitLab has no mint foreign grants, and ADR 0101
  gives GitLab apply a project access token, not a mint role.
- **Forgejo:** Not affected. Forgejo has no mint foreign grants, and ADR 0101
  does not decide Forgejo.

## Consequences

- An `installer` token cannot leave behind a foreign grant for any role. A
  grant that the token writes to a repository variable has no effect while the
  `installer` App is installed.
- Installing the `installer` App disables the repo-level foreign grants that
  the repository already has, so an admin must replace them or keep the App
  off that repository. `repos install` and `fullsend admin foreign` should
  report this.
- When the `installer` App loses access to a repository, or an admin removes
  or replaces the `installer` role in the mint configuration (for example with
  `mint remove-role installer`), the mint honors the repository variables
  again, also the ones that an `installer` token wrote. Removing the role
  leaves the App installed on each repository, so the rule no longer applies
  anywhere on that mint. Reviewing the variables alone does not close this
  window: an `installer`/`write` token that the mint issued earlier stays valid
  until it expires or is revoked, and it can write a grant variable after the
  review, also after the role is gone and the mint honors the variable again.
  The admin must therefore act in this order:
  1. Stop the mint from issuing new `installer`/`write` tokens for the affected
     repositories, for example by disabling privileged apply there, while the
     `installer` role stays configured and the App stays installed. The rule of
     this ADR then still ignores repo-level grants.
  2. Make sure that no issued `installer`/`write` token can still write:
     revoke outstanding tokens, or wait until each token issued before step 1
     has expired (a GitHub installation token lives at most one hour). Also
     wait for any apply run that was in progress at step 1 to end.
  3. Review the existing `FULLSEND_FOREIGN_*` variables of each affected
     repository and remove each grant that is not approved.
  4. Only then remove the repository from the App installation, uninstall the
     App, or remove or replace the `installer` role.

  Skipping step 1 or 2 leaves a window in which a token can write a grant that
  the mint then honors. Skipping step 3 or doing it after step 4 leaves a window
  in which the mint honors an unapproved grant. `mint remove-role installer`
  should warn about this and point to these steps. It does not revoke issued
  tokens, as it only changes the mint configuration.
- A repository that receives `installer` tokens from a different mint is not
  covered by the check of this mint.
- Each repo-level grant that the mint is about to honor adds one installation
  lookup for each target repository, unless a cached "App installed" result
  already covers it. A cached "not installed" result is not enough to honor a
  grant.
