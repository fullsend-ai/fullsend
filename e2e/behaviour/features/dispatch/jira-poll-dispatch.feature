@layer:tracker @only:jira
Feature: Jira poll dispatch

  The Jira poll input driver discovers events on Jira issues and produces
  dispatch records that trigger harness agent workflows. These scenarios
  run the real poller against a local mock Jira server, then assert on
  the dispatch records written to the output file.

  Unlike the GitHub dispatch scenarios, this does not exercise workflow
  dispatch or artifact collection — it validates the poll-to-dispatch-
  record path in isolation.

  The last scenario exercises the real CLI's argument validation only,
  with a placeholder https base_url, and never contacts Jira or the mock.

  Background:
    Given a mock Jira server

  Scenario: Jira comment with slash command produces triage dispatch
    Given a Jira issue "PROJ-101" with labels "bug"
    When a comment "/fs-triage check acceptance criteria" is added to Jira issue "PROJ-101"
    And the Jira poller runs
    Then the dispatch output contains a "triage" stage for issue "PROJ-101"

  Scenario: Jira label change produces dispatch for label-triggered harness
    Given a Jira issue "PROJ-202" with labels "backlog"
    When the label "ready-to-code" is added to Jira issue "PROJ-202"
    And the Jira poller runs
    Then the dispatch output contains a "code" stage for issue "PROJ-202"
    And the dispatch output does not contain a stage for issue "PROJ-999"

  Scenario: Jira comment from a group-backed role member resolves the correct role
    Given a Jira issue "PROJ-303" with labels "bug"
    And the "Administrators" Jira project role is backed by group "admin-group-001"
    And Jira user "admin-001" belongs to group "admin-group-001"
    When a comment "/fs-triage escalate" from Jira user "admin-001" is added to Jira issue "PROJ-303"
    And the Jira poller runs
    Then the dispatch output contains a "triage" stage for issue "PROJ-303"
    And the dispatch output attributes issue "PROJ-303" to actor "admin-001" with role "admin"

  Scenario: Jira event that fails normalized-event validation is skipped
    Given a Jira issue "PROJ-505" with labels "bug"
    And Jira issue "PROJ-505" has id "not-a-number"
    And a Jira issue "PROJ-506" with labels "bug"
    When a comment "/fs-triage check" is added to Jira issue "PROJ-505"
    And a comment "/fs-triage check" is added to Jira issue "PROJ-506"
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
