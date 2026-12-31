@skip:gitlab @skip:forgejo @layer:forge
Feature: Per-agent trigger modes on GitHub

  A command, an action by a person and an action by a bot can each
  start Review independently, without a custom CEL trigger (ADR 0110).

  Background:
    Given the enrolled test repository

  Scenario: Review runs on command and can still start Fix automatically
    Given the repository agents are configured with:
      """
      review:
        trigger_modes: {manual: true, human: false, bot: false}
      """
    And the label "fs:fix:opt-in" exists
    When the write actor opens a pull request
    Then the harness dispatch completes with an empty matrix
    And the harness "review" was dispatched exactly 0 times
    When the pull request is labeled "fs:fix:opt-in"
    Then the harness dispatch completes with an empty matrix
    # The fixture needs the open PR's head SHA. Only the registered review
    # bot's request for changes can start Fix on this opted-in human PR.
    Given a dummy agent that would:
      | description          | op            | args                                                           |
      | Emit request-changes | write_fixture | output/agent-result.json, fixtures/review/request-changes.json |
    When the write actor posts "/fs-review" on the pull request
    Then the harness "review" workflow completes successfully
    And the agent will succeed to Emit request-changes
    And the harness "review" was dispatched exactly 1 time
    And the fix agent is triggered
    And the harness "fix" was dispatched exactly 1 time

  Scenario: Review runs when a person opens a PR and ignores commands and bot labels
    Given the repository agents are configured with:
      """
      review:
        trigger_modes: {manual: false, human: true, bot: false}
      """
    And the label "fs:review:ready" exists
    And a dummy agent that would:
      | description      | op            | args                                                   |
      | Emit review JSON | write_fixture | output/agent-result.json, fixtures/review/comment.json |
    When the write actor opens a pull request
    Then the harness "review" workflow completes successfully
    And the agent will succeed to Emit review JSON
    And the harness "review" was dispatched exactly 1 time
    When the write actor posts "/fs-review" on the pull request
    Then the harness dispatch completes with an empty matrix
    And the harness "review" was dispatched exactly 0 times
    # The suite's installation bot adds this label to a human-authored PR.
    When the pull request is labeled "fs:review:ready"
    Then the harness dispatch completes with an empty matrix
    And the harness "review" was dispatched exactly 0 times
