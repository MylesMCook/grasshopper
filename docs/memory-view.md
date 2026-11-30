# Memory view (2.9.0)

The owner-approved design from the 2.9.0 prototypes. The stored data and the
five agent tools do not change; this page decides what the owner sees.

## Model

- **Kept**: a confirmed memory. Agents load it at startup.
- **New**: an unconfirmed memory other than a handoff. Agents do not load it at
  startup until the owner keeps it. Keep confirms it; Discard archives it.
- **Due for review**: a kept decision or lesson that nobody has reviewed in
  180 days. It joins New after the new memories, under "Due for review", with
  Keep, Edit and Discard. Keep marks it reviewed now without a new version;
  Edit saves a new version, which also counts as a review; Discard archives
  it. A new, kept or edited memory counts as reviewed when it is saved, and
  nothing is archived on its own. Preferences and handoffs never come due.
  This is time since the last review, not use: Grasshopper cannot tell
  whether an agent used a memory.
- **Handoff**: one per project, on every device, at most 600 characters.
  Saving a new handoff archives the previous one with a note naming its
  replacement. A handoff without a project keeps one per exact scope.
- **Where it applies**: a project, or All projects (global). Device and
  platform scopes still exist and show only when a memory has them.
- **Who saved it**: "you" for the owner's edits and kept memories the owner
  wrote; "you, in pub" for changes the owner made in a review client's app;
  otherwise the agent from its provenance.
- **Outside content**: an agent that read web pages or another MCP server's
  results before saving sets `provenance.outside_content`. A suggestion's row
  and its panel say "after reading outside content", and so does each such
  version in History, because that text could have steered the agent.

## Layout

- A permanent sidebar: New (only when there is something new), All projects,
  the five most recent projects plus the open one, and "N more" listing the
  rest by name, then Agents with status dots, Archived, Settings. The order is
  fixed when the view loads, so the owner's own changes never reshuffle it. On
  phones it becomes a menu at the top.
- The main column: the page title, search, and sections labelled in a left
  margin by where they apply, or by date for the latest handoff. Each memory is
  its title with "source · date" underneath, the same whether or not a memory
  is open, so the list never shifts. Large lists group by This week,
  the month, then Earlier, with "Show N more"; each group's label keeps the
  place ("grasshopper · This week"). New lists projects by name, so deciding
  one never moves the rest.
- A project page shows what its agents start with: the latest handoff first,
  then its own memories and the memories for every project (folded only past 8,
  and never when the project has none of its own). An empty project section
  shows only when nothing applies. The subtitle counts them, followed by "Add
  memory" and "Preview startup", which opens the exact startup context.
- Archived lists what the owner archived. Handoffs replaced by newer ones fold
  into one "Show N replaced by newer ones" line at the end.
- Opening a memory adds a right-hand panel on wide screens, replaces the list
  on laptops, and becomes a page on phones. It shows the full text, Edit,
  Move to…, Archive, then Applies to, Startup (Loads, Not until you keep it,
  Not loaded), Saved by and History. Each row's detail is "Codex · Oct 6";
  handoffs start with "handoff". A device restriction hides the platform it
  implies. History lists only earlier versions, full width: who saved each
  and when with Restore, its title where that differed, and three lines of its
  text with "Show all". It appears only when an earlier version differs. Escape closes the panel and
  focus returns to the row that opened it. Archive and restore keep the
  memory's author; the audit log records the owner's action. A handoff moves
  like any memory and becomes the current handoff where it lands; the one
  there is archived as replaced.
  The owner's own saves show "You" and the date, without internal provenance.
- Move to sets where a memory applies: a project (All projects or a durable
  project by name), a device (every device or a connected one) and an OS
  (every OS, macOS, Windows or Linux), starting at where it applies now. Move
  does nothing until something changes.
- Add memory and Edit share one form. The text box grows with the text;
  Cmd/Ctrl+Enter saves and Escape cancels. A memory the owner adds is kept at
  once and saved as a preference for the chosen project or All projects.

- A device's panel has Review, off by default. "Allow review" asks "Let pub
  read and change every memory? Its changes count as yours. Only allow this for
  an app with its own connection, not a machine's agents." before turning it
  on; "Turn off" needs no confirm. The Agents row then says "Reviews all
  memory". Review belongs to that one connection: disconnecting ends it and
  connecting again starts without it. See [Review clients](connection-flow.md#review-clients).

- The owner can name a device in its panel. The name shows wherever the
  device appears; its ID, used in tokens, scopes and provenance, never changes
  and stays visible in the panel. An empty name shows the ID again.

## Scenarios

```gherkin
Feature: Owner reviews and manages memories

  Scenario: New suggestions are reviewed in place
    Given an agent saved an unconfirmed decision in project "grasshopper"
    When the owner opens the project
    Then a "New" section lists it with Keep and Discard
    And Keep confirms it, so agents load it at startup
    And Discard archives it, so it appears under Archived as discarded

  Scenario: A suggestion saved after reading outside content says so
    Given an agent saved a suggestion after a web search
    When the owner opens New
    Then its row says "after reading outside content" beside Keep
    And its panel says "Saved after reading outside content"
    And after the owner edits it, History keeps that note on the old version

  Scenario: A kept decision comes back for review after 180 days
    Given a kept decision that nobody has reviewed for 181 days
    When the owner opens New
    Then it is listed under "Due for review" with when it was last reviewed
    And Keep marks it reviewed without a new version, so it leaves New
    And Edit saves a new version and Discard archives it
    And a kept preference of the same age is never listed

  Scenario: A suggestion that repeats a kept memory is flagged
    Given a kept memory shares most of its words with a new suggestion
    When the owner opens the suggestion
    Then the kept memory is shown as similar
    And "Keep and replace it" keeps the suggestion and archives the old one

  Scenario: Each scope keeps one handoff
    Given project "grasshopper" has a handoff
    When an agent saves a newer handoff for "grasshopper"
    Then the older handoff is archived with a note naming the newer one
    And handoffs in other scopes are unchanged

  Scenario: A project handoff reaches every device
    Given project "grasshopper" has a handoff saved for the Mac only
    When an agent on the Windows PC saves a handoff for "grasshopper"
    Then the new handoff applies to "grasshopper" on every device
    And the Mac-only handoff is archived as replaced

  Scenario: An overlong handoff is refused
    When an agent saves a 601-character handoff
    Then nothing is saved and the error names the 600-character limit

  Scenario: A memory moves to another project or every project
    Given a kept memory in project "grasshopper"
    When the owner moves it to All projects or to project "tempus"
    Then a copy with the same text, purpose and source applies there
    And the original is archived with a note naming the copy
    And retrying the same move does not create a second copy
    And a device or OS restriction stays unless the owner changes it

  Scenario: A device rule moves to every device
    Given a kept memory that applies only on "mac-mini" and macOS
    When the owner moves it to every device and every OS
    Then a copy applies everywhere with the same text and author
    And the device-only original is archived with a note naming the copy

  Scenario: The owner adds a memory
    Given the owner is on project "grasshopper"
    When the owner adds "Prefer short answers."
    Then it applies to "grasshopper" unless the owner picks another place
    And it is kept, so agents load it at startup
    And retrying the same save does not create a second memory

  Scenario: A project page shows what agents start with
    Given 9 memories apply to every project and none only to "grasshopper"
    When the owner opens "grasshopper"
    Then all nine are listed without unfolding or an empty "grasshopper" section
    And the subtitle says "9 memories apply here"
    And "Preview startup" opens the startup context for "grasshopper"

  Scenario: Replaced handoffs do not bury archived memories
    Given the owner archived one memory and 12 handoffs were replaced
    When the owner opens Archived
    Then the archived memory is listed with Restore
    And the replaced handoffs fold into "Show 12 replaced by newer ones"

  Scenario: The owner names a device without changing its ID
    Given a paired machine with the ID "HPLT-1234"
    When the owner names it "Work laptop"
    Then Agents and memories scoped to it show "Work laptop"
    And its panel still shows "ID: HPLT-1234"
    And a replacement credential for that machine keeps the name

  Scenario: Agents show when each machine last connected
    Given a paired machine authenticated two minutes ago
    When the owner opens Agents
    Then the machine shows as active with its last-seen time
    And a revoked machine shows no activity

  Scenario: The owner reviews memory from another app
    Given the owner allowed review for the connected device "pub"
    When the owner keeps or edits a memory in pub
    Then the memory view shows it as saved by "you, in pub"
    And disconnecting pub or turning review off stops it at once

  Scenario: Edits never overwrite newer changes
    Given an agent changed a memory while the owner was editing it
    When the owner saves
    Then nothing is overwritten
    And the owner sees both versions and keeps one
```

Server behavior is covered by `internal/memory/handoff_retention_test.go`,
`internal/memory/client_tokens_test.go`, `internal/memory/review_due_test.go`,
`internal/memory/outside_content_test.go`,
`internal/service/visualizer_review_test.go`,
`internal/service/visualizer_move_test.go`,
`internal/service/visualizer_create_test.go` and
`internal/service/review_grant_test.go`. Browser behavior is covered by
`internal/service/visualizer/app.test.cjs`.
