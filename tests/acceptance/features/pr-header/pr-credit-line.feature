Feature: A SageOx Credit Line on a Pull Request
  When Devon opens a pull request for work an AI coworker did, ox gives him a
  thin one-line credit to paste at the TOP of the PR description — the
  human-facing counterpart to the SageOx-Session: trailer at the bottom. The line
  links the session(s), plan(s), and recorded discussion(s) that produced the
  change and names the team they belong to, so a reviewer sees the provenance at
  a glance and can go read it. The promise under test is what Devon can paste and
  what a reviewer can reach, not the exact markup: the line links only what a
  reviewer can open, says nothing when it has nothing to link, and quietly
  disappears when a team has turned it off.

  See also: config/settings-that-matter.feature

  Rule: The credit line links the work that produced the PR

    Scenario: Devon asks for the credit line on a session that made a plan
      Given Devon's AI coworker recorded a session and saved a plan
      When Devon asks ox for the PR header
      Then the line names Devon's team
      And the line links to the session
      And the line links to the plan

    Scenario: Devon credits a recorded discussion the PR came directly out of
      Given Devon's team recorded a discussion that this PR implements
      When Devon asks ox for the PR header naming that discussion
      Then the line links to the discussion
      And a reviewer can open it from the PR description

    Scenario: Avery reads the credit line on a teammate's PR
      Given Devon's PR carries the credit line
      When Avery opens the PR to review it
      Then Avery can reach the session, plan, and discussion behind the change
      And the line costs a single row above Devon's description

  Rule: A credit line that links nothing is not shown at all

    A header exists so a reviewer can go look. A wordmark with no session, plan,
    or discussion behind it is a logo stamp on someone's pull request, not
    provenance — so ox would rather say nothing.

    Scenario: A PR opened outside any recorded session
      Given Devon has no recorded session, plan, or discussion for this work
      When Devon asks ox for the PR header
      Then ox emits no line
      And ox explains that a team name alone is not a credit

    Scenario: The team is configured but nothing was recorded
      Given Devon's repository names his team
      And Devon has no recorded session, plan, or discussion for this work
      When Devon asks ox for the PR header
      Then ox emits no line

    Scenario: Only a plan survives to be credited
      Given Devon's session cannot be linked
      But Devon saved a plan during it
      When Devon asks ox for the PR header
      Then the line still renders and links the plan
      And the line does not link the session

  Rule: A reviewer never gets a link that cannot open

    Scenario: The session has not finished uploading yet
      Given Devon's session has not been confirmed on the server
      When Devon asks ox for the PR header
      Then the line does not link that session
      And ox explains the session will be linkable once it uploads

    Scenario: The unconfirmed session was the only thing to credit
      Given Devon's session has not been confirmed on the server
      And Devon has no plan or discussion to credit
      When Devon asks ox for the PR header
      Then ox emits no line
      And Devon is not left with a credit that leads nowhere

  Rule: The header and the trailer are both present, and the team can opt out

    Scenario: The credit line does not replace the machine trailer
      Given Devon pastes the PR header at the top of his PR body
      When Devon finishes the PR body
      Then the SageOx-Session trailer still sits on the last line

    Scenario: A team turns the credit line off
      Given Devon's team has set the PR header to off
      When Devon asks ox for the PR header
      Then ox emits no line
      And ox tells Devon how to turn it back on

  Rule: The credit line carries the SageOx logo of the moment

    The logo is part of the brand rollout every SageOx surface follows at once.
    Until the new logo is on, the line shows the current SageOx wordmark; once it
    is on, the line shows the new green SageOx logo, in the shade made for the
    reader's light or dark theme. A PR body is a snapshot, so a line pasted
    earlier keeps the logo it was pasted with.

    # What is proven, and what is not. Two tests cover which logo ox WRITES into
    # the line: TestPRHeaderCommand_LogoFollowsNewLogoRollout in the ox CLI's PR
    # header command tests, and TestRender_logoFollowsNewLogoRollout in the credit
    # line renderer's unit tests, which also pins which shade is offered to which
    # theme. That is the whole of Devon's scenario. Neither test opens a PR, loads
    # an image or observes a theme, so Avery's scenario is covered only as far as
    # the line ox emits; what Avery sees is a specification pending end-to-end
    # proof. The third scenario is a specification too: no test pastes a line and
    # flips the rollout afterwards.

    Scenario: Devon pastes the credit line before the new logo rolls out
      Given the new SageOx logo has not rolled out to Devon's team
      When Devon asks ox for the PR header
      Then the line shows the current SageOx wordmark
      And the line does not show the new logo

    Scenario: Avery reads a credit line pasted after the new logo rolled out
      Given the new SageOx logo has rolled out to Devon's team
      And Devon pasted the PR header into his PR
      When Avery reads the PR
      Then the line shows the new green SageOx logo
      And in a light theme the logo is in the shade made for a light page
      And in a dark theme the logo is in the shade made for a dark page
      And the line no longer shows the old wordmark

    Scenario: A credit line pasted before the rollout keeps its logo
      Given Devon pasted the PR header into a PR before the new logo rolled out
      When the new SageOx logo rolls out to Devon's team
      Then the line already in that PR still shows the logo it was pasted with
      And only credit lines Devon asks ox for from then on show the new logo
