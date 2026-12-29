@layer:tracker
Feature: OWNERS file authorization for bash routing

  Verify that the OWNERS-file authorization path fires when
  owners_file is in the authorization providers list in config.yaml. Scenarios
  trigger via issues.opened, which unconditionally calls
  is_event_actor_authorized and exercises has_repo_permission.

  The outsider identity (TEST_ACTOR_OUTSIDER_PAT) has no collaborator
  access, so authorization succeeds only through OWNERS. The cases where
  OWNERS does not authorize are in owners-auth-limits.feature.

  Background:
    Given the enrolled test repository

  Scenario: Triage dispatches via OWNERS approver path when enabled
    Given an OWNERS file listing the outsider as an approver
    And OWNERS authorization is enabled
    And a dummy agent that would:
      | description          | op            | args                                                      |
      | Prove execution      | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
    When the outsider opens an issue for OWNERS auth testing
    Then the triage workflow completes successfully
    And the agent will succeed to Prove execution
    And the triage workflow logs contain "##[notice]OWNERS file resolved user"
    And the triage workflow logs contain "as approver (requested: triage)"

  Scenario: OWNERS alias resolves to grant access
    Given an OWNERS file with alias "test-team" as approver
    And an OWNERS_ALIASES file mapping "test-team" to the outsider
    And OWNERS authorization is enabled
    And a dummy agent that would:
      | description          | op            | args                                                      |
      | Prove execution      | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
    When the outsider opens an issue for OWNERS auth testing
    Then the triage workflow completes successfully
    And the agent will succeed to Prove execution
    And the triage workflow logs contain "##[notice]OWNERS file resolved user"
    And the triage workflow logs contain "as approver (requested: triage)"

  Scenario: OWNERS reviewer can triage
    Given an OWNERS file listing the outsider as a reviewer only
    And OWNERS authorization is enabled
    And a dummy agent that would:
      | description          | op            | args                                                      |
      | Prove execution      | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
    When the outsider opens an issue for OWNERS auth testing
    Then the triage workflow completes successfully
    And the agent will succeed to Prove execution
    And the triage workflow logs contain "##[notice]OWNERS file resolved user"
    And the triage workflow logs contain "as reviewer (requested: triage)"
