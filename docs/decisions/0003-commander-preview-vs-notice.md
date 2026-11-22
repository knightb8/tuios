---
id: 3
title: Commander previews name panes as the tree does, and read apart from notices
kind: UI
status: accepted
date: 2026-11-22
---

# Decision Record 0003: Display names in move previews, and previews told apart from notices

## 1. Context & Problem Statement

Bug 3 in issue #2309. Two problems:

1. `NavigatorMovePreview()` named panes by `navPane.Title`, the program's
   title. The tree rows name a pane by `navPane.Name`, the display name
   (`getWindowDisplayName`: a name the person gave it, else the title). A
   renamed pane read as "build" in the tree and as "zsh" in the preview.
2. The preview of the move under the cursors, the notice while the move is
   out, and the notice once it is done were all the same text ("Move 'x'
   under 'y'"), in the same place and style. Nothing said whether a move was
   proposed or had already happened.

## 2. Decision

1. A pane is named in previews and notices by `navPane.label()`: `Name`,
   else `Title`, else its ID.
2. The three states read differently:
   - **Preview** (nothing done yet): the key that would do it comes first,
     `[m] Move 'x' under 'y'`. An invalid one keeps `✕` and the muted ink.
   - **In flight**: `Moving 'x' under 'y'…`.
   - **Done**: `Moved 'x' under 'y'`. A reorder reads `Reordering` /
     `Reordered`.
   `NavigatorMovePreview()` keeps returning the imperative text. The tense
   is applied by `navMoveTense` where the notice is set, and the `[m]` prefix
   where the preview is drawn (search line and the right panel's footer).

## 3. BDD Scenarios

```gherkin
Scenario: A renamed pane is named by its display name in the preview
  Given pane "p1" is titled "zsh" and named "build"
  When the commander previews moving "p1" under "p2"
  Then the preview reads "Move 'build' underneath ..."
  And it does not contain "zsh"

Scenario: A pane with no name falls back to its title
  Given pane "p2" is titled "logs" and has no name
  Then the preview names it "logs"

Scenario: A preview reads as a proposal
  Given a valid move is under the cursors
  Then the search line reads "[m] Move ..."

Scenario: A finished move reads as done
  When the move's answer arrives
  Then the search line reads "Moved ..."
  And it carries no "[m]" key hint
```
