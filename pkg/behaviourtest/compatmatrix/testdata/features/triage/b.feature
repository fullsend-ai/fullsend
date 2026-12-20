Feature: Fixture tracker feature

  Rule: a rule groups scenarios

    @playback
    Scenario Outline: outline for <actor>
      Given a step for <actor>

      Examples:
        | actor |
        | write |
