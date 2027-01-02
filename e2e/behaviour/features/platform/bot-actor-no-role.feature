@skip:gitlab
Feature: Authorization of actors without a bot role

  Comments of actors that have no registered bot role. The registered role
  bots, and why bot actors have their own files, are in
  bot-actor-authorization.feature.

  Background:
    Given the enrolled test repository
    And a custom harness "needs-review-bot" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-needs-review-bot
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        ((event.transition.kind == "comment_added"
          && has(event.transition.comment.command)
          && event.transition.comment.command == "/fs-do")
         || event.transition.kind == "review_submitted")
        && has(event.actor.bot_role)
        && event.actor.bot_role == "review"
      """
    And a custom harness "needs-coder-bot" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-needs-coder-bot
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        ((event.transition.kind == "comment_added"
          && has(event.transition.comment.command)
          && event.transition.comment.command == "/fs-do")
         || event.transition.kind == "review_submitted")
        && has(event.actor.bot_role)
        && event.actor.bot_role == "coder"
      """
    And a custom harness "needs-triage-bot" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-needs-triage-bot
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        ((event.transition.kind == "comment_added"
          && has(event.transition.comment.command)
          && event.transition.comment.command == "/fs-do")
         || event.transition.kind == "review_submitted")
        && has(event.actor.bot_role)
        && event.actor.bot_role == "triage"
      """
    And a custom harness "on-label" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-on-label
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        event.transition.kind == "label_changed"
        && event.transition.label.name == "do-it"
      """
    And a custom harness "on-review" with:
      """
      agent: agents/triage.md
      role: triage
      slug: fullsend-ai-on-review
      model: opus
      image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
      policy: policies/base.yaml
      trigger: |
        event.transition.kind == "review_submitted"
      """
    And a dummy agent that would:
      | description | op            | args                                               |
      | Prove run   | write_fixture | output/bot-auth-ok.json, fixtures/dispatch/ok.json |

  # The write actor is a human with no bot role, and the e2e bot has no
  # registered role, so the lookup denies its comment before CEL. Neither
  # dispatches a role harness. The label that follows still dispatches the
  # label harness for both (label-added events skip the lookup), so the
  # denial cannot pass because the harnesses never loaded.
  Scenario Outline: <actor> posts "/fs-do" and labels the issue "do-it" without a bot role
    Given the label "do-it" exists
    And an issue
    When the <actor> posts "/fs-do" on the issue
    Then the harness dispatch completes with an empty matrix
    When the <actor> labels the issue "do-it"
    Then the harness "on-label" workflow completes successfully
    And the harness "needs-review-bot" was dispatched exactly 0 times
    And the harness "needs-coder-bot" was dispatched exactly 0 times
    And the harness "needs-triage-bot" was dispatched exactly 0 times
    And the harness "on-label" was dispatched exactly 1 times

    Examples:
      | actor       |
      | write actor |
      | e2e bot     |
