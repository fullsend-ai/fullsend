# Behaviour tests request triage via the fs:triage:ready label (issues event).
# The per-repo shim ignores /fs-triage issue_comment events from bot users; CI
# uses minted e2e installation tokens, so label dispatch is the supported path.
@layer:tracker
Feature: Manual triage via fs:triage:ready label

  Scenario: Triage queues Code and sandbox blocks disallowed URL
    Given the enrolled test repository
    And the label "fs:triage:ready" exists
    And a dummy agent that would:
      | description      | op            | args                                                      | expect |
      | Search for foo   | url_get       | https://www.google.com/search?q=foo                       | fail   |
      | Emit triage JSON | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |        |
    And an issue
    When the issue is labeled "fs:triage:ready"
    Then the triage workflow completes successfully
    And the run selected the "dummy" runtime
    And the agent will fail to Search for foo
    And the agent will succeed to Emit triage JSON
    And the issue has exactly one of the labels "fs:code:ready" or "ready-to-code"
