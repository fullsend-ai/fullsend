# Every agent run appends its result as a new comment (#9334). On a re-run,
# the bot's earlier results are minimized as outdated (#9957): post-review
# minimizes the earlier review comments, and post-comment the earlier
# risk-assessment comments. This scenario reviews the same pull request
# twice and asserts that the review and the risk assessment each have one
# visible comment, and that the first run's comments are minimized.
#
# An on-demand review trigger (as in review-cel-route.feature) keeps the
# pull-request-opened event from starting a review before the dummy agent
# is set: its result names the pull request's head SHA (<pr_head_sha>),
# so it can only be written once the pull request exists, and a result
# naming any other commit is discarded as stale-head.
# @skip:gitlab because GitLab cannot minimize a comment: there, earlier
# results stay visible.
@skip:gitlab
Feature: Re-running review folds the earlier results as outdated

  Scenario: A second review run minimizes the first review and risk-assessment comments
    Given the enrolled test repository
    And the repository agents are configured with:
      """
      review:
        trigger: >
          event.transition.kind == "comment_added"
          && has(event.entity.linked_change_proposal)
          && has(event.transition.comment.command)
          && event.transition.comment.command == "/fs-review"
          && event.actor.kind == "human"
      """
    When the write actor opens a pull request
    And a dummy agent that would:
      | description      | op            | args                                                             |
      | Emit review JSON | write_fixture | output/agent-result.json, fixtures/review/comment-with-risk.json |
    And the write actor posts "/fs-review" on the pull request
    Then the harness "review" workflow completes successfully
    And the pull request has 1 visible comment matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->"
    And the pull request has 1 visible comment matching "<!-- fullsend:risk-assessment(:[a-zA-Z0-9_-]+)? -->"
    When the write actor posts "/fs-review" on the pull request
    Then the harness "review" workflow completes successfully
    And every comment on the pull request matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->" other than the last is minimized
    And every comment on the pull request matching "<!-- fullsend:risk-assessment(:[a-zA-Z0-9_-]+)? -->" other than the last is minimized
    And the pull request has 1 visible comment matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->"
    And the pull request has 1 visible comment matching "<!-- fullsend:risk-assessment(:[a-zA-Z0-9_-]+)? -->"
