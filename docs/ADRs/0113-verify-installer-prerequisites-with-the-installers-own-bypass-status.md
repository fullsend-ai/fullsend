---
title: "113. Verify installer prerequisites with the installer App's own bypass status"
status: Accepted
relates_to:
  - agent-infrastructure
  - security-threat-model
topics:
  - installation
  - mint
  - repos
---

# 113. Verify installer prerequisites with the installer App's own bypass status

Date: 2026-12-23

## Status

Accepted

## Context

[ADR 0101](0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)
makes privileged apply of `repos.yaml` conditional on an enforcing ruleset or
branch protection rule, verified by the mint at each `installer`/`write`
issuance. The `installer` levels have no Administration permission, and ADR 0101
does not say which credential reads the protection settings. This ADR inherits
two assumptions from ADR 0101 and
[#10343](https://github.com/fullsend-ai/fullsend/issues/10343), not re-verified
against the GitHub REST reference: the classic rule needs Administration read,
and GitHub hides ruleset bypass actors from callers without ruleset write
access.

The question that matters for apply is whether the `installer` App itself can
bypass the rules. The ruleset detail carries a `current_user_can_bypass` field
that answers for the calling identity, and the branch rules read of
[#10576](https://github.com/fullsend-ai/fullsend/pull/10576) lists the rulesets
that apply to a branch without Administration. This ADR aims to gate `write` on
those two reads.

## Options

- **Administration read on an `installer` level.** Rejected: a workflow token
  could then read every repository setting.
- **The mint reads the installer App's own bypass status with an internal
  `installer`/`read` token.** No new App or permission. Chosen for rulesets.
- **A separate `verifier` App with Administration read.** Needed only for the
  classic rule. It adds one App per repository and a mint-held key. Deferred.

## Decision

We have the mint check the default-branch rulesets with the `installer` App's
own bypass status before it releases an `installer`/`write` token.

- **Check.** The mint creates a short-lived `installer`/`read` token for the
  calling repository, uses it only inside the mint, and discards it. With it the
  mint lists the active rulesets that apply to the default branch, inherited
  ones included, and reads each one's `current_user_can_bypass`: `always`,
  `pull_requests_only`, `never` or `exempt`.
- **Withhold `write`.** The mint rejects the issuance when the result is
  unknown (a read fails, or the field is absent or unlisted); when any
  applicable ruleset reports anything but `never`; or when the rulesets that
  report `never` do not together require a pull request, at least one approval,
  code owner review, dismissal of stale approvals on new commits, and approval
  of the latest reviewable push by someone other than its pusher.
- **Every request.** The mint runs this on every `installer`/`write` request,
  re-runs of an earlier merge included, and never reuses a result.
- **Other bypass actors.** The mint check does not show that no other actor can
  push an unreviewed `repos.yaml` change. At bootstrap, the repository admin
  verifies `code_owners` and `CODEOWNERS`, checks the bypass lists of all
  applicable rulesets, and resolves any bypass that skips required review, as
  [#10708](https://github.com/fullsend-ai/fullsend/issues/10708) describes. A
  later change to another actor's bypass access is an accepted risk, because
  someone with ruleset-write access can already disable the ruleset. That covers
  other actors only, not the `installer` App.
- **Other callers.** The dry run and `repos status` read the same data with
  `installer`/`read` and only report it. `repos install` verifies with the
  admin's credential, as ADR 0101 requires.
- **Classic rule.** A repository protected only by a classic rule does not pass.
  A later ADR decides a `verifier` credential if that need is shown.

## Validation

GitHub filling in `current_user_can_bypass` for an App installation token and
for inherited rulesets is not yet confirmed. A sandbox run in the style of
experiment 0033, covering the cases of
[#10343](https://github.com/fullsend-ai/fullsend/issues/10343), must record the
field for each case with an `installer` App token, including an inherited
organization ruleset, before
[#10706](https://github.com/fullsend-ai/fullsend/issues/10706) relies on the
check. #10343 stays open for it. A missing or differing result keeps `write`
blocked and sends this decision back for revision.

## Forge scope

- **GitHub:** Decided here. GHES and the Emulator are tracked in
  [#10384](https://github.com/fullsend-ai/fullsend/issues/10384).
- **GitLab:** Not decided here; ADR 0101 leaves it to a later decision.
- **Forgejo:** Unaffected.

## Consequences

- No installer token has Administration, no App is added, and the internal
  token never leaves the mint.
- Each `installer`/`write` issuance costs one internal token and one read per
  applicable ruleset.
- Classic-rule-only repositories do not pass until a need for the classic read
  is shown.
- The admin's bootstrap check and the accepted later risk for other actors are
  stated under Decision.
- [#10372](https://github.com/fullsend-ai/fullsend/issues/10372) and
  [#10706](https://github.com/fullsend-ai/fullsend/issues/10706) must use the
  actors and credentials that this ADR names.
