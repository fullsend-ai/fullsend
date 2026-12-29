@layer:tracker
Feature: Limits of OWNERS file authorization for bash routing

  The cases where the OWNERS-file path of owners-auth.feature must not
  authorize. The outsider identity (TEST_ACTOR_OUTSIDER_PAT) has no
  collaborator access: the denial scenario verifies a reviewer cannot
  escalate to write-level access. The write actor (TEST_ACTOR_WRITE_PAT) has
  write-level collaborator access and is NOT in OWNERS, so the fallthrough
  scenario verifies that OWNERS misses correctly fall back to the
  collaborator API.

  Background:
    Given the enrolled test repository

  Scenario: OWNERS reviewer is denied write-level access
    Given an OWNERS file listing the outsider as a reviewer
    And OWNERS authorization is enabled
    And an issue
    When the outsider posts "/fs-code" on the issue
    Then the dispatch run does not authorize via OWNERS

  Scenario: Unlisted collaborator falls through to API authorization
    Given an OWNERS file listing the outsider as a reviewer only
    And OWNERS authorization is enabled
    And a dummy agent that would:
      | description          | op            | args                                                      |
      | Prove execution      | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
    When the write actor opens an issue for OWNERS auth testing
    Then the triage workflow completes successfully
    And the agent will succeed to Prove execution
    And the triage workflow logs do not contain "##[notice]OWNERS file resolved user"

  Scenario: OWNERS approver is not authorized when not opted in
    Given an OWNERS file listing the outsider as an approver
    And a dummy agent that would:
      | description          | op            | args                                                      |
      | Prove execution      | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
    When the outsider opens an issue for OWNERS auth testing
    Then the triage workflow completes successfully
    And the triage agent did not run
    And the triage workflow logs do not contain "##[notice]OWNERS file resolved user"
