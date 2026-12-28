@layer:tracker @only:jira
Feature: Jira poll dispatch

  The real Jira poller runs against a mock Jira server with the production trigger matching, and the poller scenarios
  check the dispatch records it writes; the last scenario runs only the CLI's argument validation. On Jira a label
  asks for an agent (ADR 0096); the mock adds labels as Jira user changer-001, a direct Developers role member.

  Background:
    Given a mock Jira server
    And a local harness "triage" with role "triage" and trigger:
      """
      event.transition.kind == "label_changed" && event.transition.label.action == "added" && event.transition.label.name == "ready-for-triage"
      """
    And a local harness "code" with role "coder" and trigger:
      """
      event.transition.kind == "label_changed" && event.transition.label.action == "added" && event.transition.label.name == "ready-to-code"
      """

  Scenario: Jira ready-for-triage label produces triage dispatch
    Given a Jira issue "PROJ-101" with labels "bug"
    When the label "ready-for-triage" is added to Jira issue "PROJ-101"
    And the Jira poller runs
    Then the dispatch output contains a "triage" stage for issue "PROJ-101"

  Scenario: Jira label change produces dispatch for label-triggered harness
    Given a Jira issue "PROJ-202" with labels "backlog"
    When the label "ready-to-code" is added to Jira issue "PROJ-202"
    And the Jira poller runs
    Then the dispatch output contains a "code" stage for issue "PROJ-202"
    And the dispatch output does not contain a stage for issue "PROJ-999"

  Scenario: Jira label from a group-backed role member resolves the correct role
    Given a Jira issue "PROJ-303" with labels "bug"
    And the "Administrators" Jira project role is backed by group "admin-group-001"
    And Jira user "changer-001" belongs to group "admin-group-001"
    When the label "ready-for-triage" is added to Jira issue "PROJ-303"
    And the Jira poller runs
    Then the dispatch output contains a "triage" stage for issue "PROJ-303"
    And the dispatch output attributes issue "PROJ-303" to actor "changer-001" with role "admin"

  Scenario: Jira event that fails normalized-event validation is skipped
    Given a Jira issue "PROJ-505" with labels "bug"
    And Jira issue "PROJ-505" has id "not-a-number"
    And a Jira issue "PROJ-506" with labels "bug"
    When the label "ready-for-triage" is added to Jira issue "PROJ-505"
    And the label "ready-for-triage" is added to Jira issue "PROJ-506"
    And the Jira poller runs
    Then the dispatch output does not contain a stage for issue "PROJ-505"
    And the poll log says the event for issue "PROJ-505" was skipped
    And the dispatch output contains a "triage" stage for issue "PROJ-506"

  Scenario: Jira poll cycle stops at its dispatch record limit and the next cycle serves the rest
    Given a Jira issue "PROJ-601" with labels "backlog"
    And a Jira issue "PROJ-602" with labels "backlog"
    And a Jira issue "PROJ-603" with labels "backlog"
    And a Jira issue "PROJ-604" with labels "backlog"
    # PROJ-601's label starts no agent: it adds no record, so it takes no room in the cycle.
    And the label "documentation" was added to Jira issue "PROJ-601" 40 minutes ago
    And the label "ready-to-code" was added to Jira issue "PROJ-602" 10 minutes ago
    And the label "ready-to-code" was added to Jira issue "PROJ-603" 20 minutes ago
    And the label "ready-to-code" was added to Jira issue "PROJ-604" 30 minutes ago
    When the Jira poller runs with a limit of 2 dispatch records per cycle
    Then the dispatch output holds 2 dispatch records
    And the dispatch output contains a "code" stage for issue "PROJ-604"
    And the dispatch output contains a "code" stage for issue "PROJ-603"
    When the Jira poller runs with a limit of 2 dispatch records per cycle
    Then the dispatch output holds 1 dispatch record
    And the dispatch output contains a "code" stage for issue "PROJ-602"

  Scenario: fullsend poll refuses a target repo whose path contains ..
    When fullsend poll runs the Jira poller with target repo "test-org/.."
    Then fullsend poll fails with "must not contain '..'" and writes no dispatch output
