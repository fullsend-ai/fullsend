Feature: Harness CEL dispatch on submitted pull request reviews

  Background:
    Given the enrolled test repository

  Scenario: PR review dispatches review-only harness
    Given a custom harness "review-ping" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-review-ping
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        event.entity.kind == "change_proposal"
        && event.transition.kind == "review_submitted"
        && event.transition.review.state == "commented"
      """
    And a dummy agent that would:
      | description              | op           | args                                                    |
      | Prove review execution   | write_fixture| output/dispatch-review-ok.json, fixtures/dispatch/ok.json |
    When a pull request is opened
    And the write actor submits a review comment on the pull request
    Then the harness "review-ping" workflow completes successfully
    And the agent will succeed to Prove review execution
