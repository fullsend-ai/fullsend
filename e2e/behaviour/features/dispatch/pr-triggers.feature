Feature: Harness CEL dispatch on pull request triggers

  Background:
    Given the enrolled test repository

  Scenario: PR label dispatches PR-only harness but not issue-only harness
    Given a custom harness "pr-ping" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-pr-ping
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        event.entity.kind == "change_proposal"
        && event.transition.kind == "label_changed"
        && event.transition.label.name == "ready-for-pr-ping"
      """
    And a custom harness "issue-only-ping" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-issue-only-ping
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        event.entity.kind == "work_item"
        && event.transition.kind == "label_changed"
        && event.transition.label.name == "ready-for-pr-ping"
      """
    And a dummy agent that would:
      | description             | op           | args                                                    |
      | Prove PR execution      | write_fixture| output/dispatch-pr-ok.json, fixtures/dispatch/ok.json    |
    When a pull request is opened
    And the pull request is labeled "ready-for-pr-ping"
    Then the harness "pr-ping" workflow completes successfully
    And the agent will succeed to Prove PR execution
    And the harness "pr-ping" was dispatched exactly 1 time
    And the harness "issue-only-ping" agent did not run
