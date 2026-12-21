@layer:tracker @only:jira
Feature: Jira dispatch transport bounds

  The GitLab dispatch transport drops state.labels past a 1024-byte JSON
  prefix before trigger matching and before encoding. On Jira a person asks
  for an agent with a label; a comment starts none, even one a trigger
  matches (ADR 0096). The real Jira poller runs against a mock Jira server
  with the production CEL trigger matching and the real GitLab dispatch
  door, and a fake GitLab API records each agent pipeline it is asked to create.

  Background:
    Given a mock Jira server
    And a local harness "code" with role "coder" and trigger:
      """
      event.source.system == "jira"
      && event.entity.kind == "work_item"
      && event.transition.kind == "label_changed"
      && event.transition.label.action == "added"
      && "ready-to-code" in event.state.labels
      """
    And a local harness "triage" with role "triage" and trigger:
      """
      event.source.system == "jira"
      && event.entity.kind == "work_item"
      && ((event.transition.kind == "label_changed"
          && event.transition.label.action == "added"
          && event.transition.label.name == "ready-for-triage")
        || (event.transition.kind == "comment_added"
          && has(event.transition.comment.command)
          && event.transition.comment.command == "/fs-triage"
          && event.actor.kind == "human"))
      """
    And the Jira poller dispatches to the GitLab project "group/sub/project"

  Scenario: A trigger keyed on a label past the transport bound does not fire
    Given a Jira issue "PROJ-501" with labels "backlog"
    And 30 pad labels of 40 characters on Jira issue "PROJ-501"
    And the label "ready-to-code" is added to Jira issue "PROJ-501"
    And a Jira issue "PROJ-503" with labels "backlog"
    And 20 pad labels of 40 characters on Jira issue "PROJ-503"
    And the label "ready-to-code" is added to Jira issue "PROJ-503"
    And a Jira issue "PROJ-502" with labels "backlog"
    And the label "ready-to-code" is added to Jira issue "PROJ-502"
    When the Jira GitLab poller runs
    Then no agent pipeline was created for issue "PROJ-501"
    And an agent pipeline was created for issue "PROJ-503"
    And an agent pipeline was created for issue "PROJ-502"

  Scenario: A comment on a Jira issue starts no agent, even when a trigger matches it
    Given a local harness "acceptance" with role "triage" and trigger:
      """
      event.source.system == "jira"
      && event.transition.kind == "comment_added"
      && event.transition.comment.body.contains("acceptance criteria")
      """
    And a Jira issue "PROJ-601" with labels "bug"
    And a comment "/fs-triage" is added to Jira issue "PROJ-601"
    And a Jira issue "PROJ-602" with labels "bug"
    And a comment "Please check the acceptance criteria" is added to Jira issue "PROJ-602"
    And a Jira issue "PROJ-603" with labels "bug"
    And the label "ready-for-triage" is added to Jira issue "PROJ-603"
    When the Jira GitLab poller runs
    Then no agent pipeline was created for issue "PROJ-601"
    And no agent pipeline was created for issue "PROJ-602"
    And an agent pipeline was created for issue "PROJ-603"
