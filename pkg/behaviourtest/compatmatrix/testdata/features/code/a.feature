Feature: Fixture forge feature

  Scenario: untagged scenario
    Given a step

  @skip:gitlab
  Scenario: scenario skipped on GitLab
    Given a step

  @requires:capability:x
  Scenario: scenario gated on capability x
    Given a step
