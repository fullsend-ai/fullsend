@skip:gitlab
Feature: Bot actor authorization

  Bot actors by registered role (ADR 0107). Human actors are in
  actor-authorization.feature. The matrices are separate files on purpose:
  bot rows need role-bot workflows pushed to the leased repository and
  harnesses that trigger on event.actor.bot_role, and the bot-role lookup is
  GitHub-only, hence @skip:gitlab, while the human matrix is not.

  This file holds the comments of registered role bots. The actors without a
  bot role are in bot-actor-no-role.feature and the pull request reviews in
  bot-actor-reviews.feature, so each file fits on one emulator shard.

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

  # A registered role bot's "/fs-do" comment reaches `fullsend dispatch`
  # through the shim, which forwards `/fs-` comments from bots. The bot-role
  # lookup recognizes the role and dispatches the harness of that role only.
  # The label harness runs after the bot labels the issue, which skips the
  # lookup.
  Scenario Outline: registered <actor> posts "/fs-do" and labels the issue "do-it"
    Given the label "do-it" exists
    And an issue
    When the <actor> posts "/fs-do" on the issue
    Then the harness "<harness>" workflow completes successfully
    When the <actor> labels the issue "do-it"
    Then the harness "on-label" workflow completes successfully
    And the harness "needs-review-bot" was dispatched exactly <needs-review-bot> times
    And the harness "needs-coder-bot" was dispatched exactly <needs-coder-bot> times
    And the harness "needs-triage-bot" was dispatched exactly <needs-triage-bot> times
    And the harness "on-label" was dispatched exactly 1 times

    Examples:
      | actor      | harness          | needs-review-bot | needs-coder-bot | needs-triage-bot |
      | review bot | needs-review-bot | 1                | 0               | 0                |
      | coder bot  | needs-coder-bot  | 0                | 1               | 0                |
      | triage bot | needs-triage-bot | 0                | 0               | 1                |
