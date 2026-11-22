---
id: 5
title: One mover seam for commander moves, and undo through it
kind: AR
also: [UI, CP]
status: accepted
date: 2026-11-22
---

# Decision Record 0005: The mover seam and the undo stack (`u`)

## 1. Context & Problem Statement

Issue #2309 asked for two things:

1. A way back from an accidental move. Until now that meant working out the
   inverse by hand and making it.
2. One move semantics for the CLI and the TUI.

`NavigatorMoveItem` spoke `move-window` and `set-workspace-order` directly,
in three branches, each with its own dial and error text. A single daemon
verb would give one semantics. But it changes the wire protocol, and the
upstream pull request should not depend on that.

## 2. Decision

### 2.1 The seam

A commander move is a value, `navMove`:

| Field | Meaning |
|-------|---------|
| `Host` | machine of both sessions (cross-machine moves are refused) |
| `FromSession`, `ToSession` | where the windows are, where they go |
| `Windows` | the windows to move, in order |
| `Workspace` | landing workspace in `ToSession` |
| `Beside`, `Side` | place the one window next to this pane, on this side |
| `Order` | when set, a reorder of `FromSession`'s workspaces instead |

`navMover` carries it out and reports `navMoveResult{Moved}`: the windows
that moved, by the IDs their new session knows them by, in order. A failure
part way returns what moved before it, with the error.

`navComposedMover` is the only mover on this branch. It builds a move from
the verbs every supported daemon has:

- a reorder is one `set-workspace-order`
- a window to a pane of the same session is `move-window` with `beside`
- any other window move is `move-window` with `workspace` (and `to_session`),
  then `beside` in the destination, using the `window_id` it returned

The navigator picks its mover in `OpenNavigator` (`navDefaultMover`). The
commander builds `navMove` values and never names a verb.

### 2.2 Optional daemon verb: a separate branch

A daemon verb taking a source ID and a destination ID is the second mover,
on `feat/commander-move-verb`, stacked on this branch (DR-0006). That
branch adds the verb, its catalogue entry and its CLI command, and a mover
that calls it. When the daemon's `list-verbs` lacks it, the navigator falls
back to the composed mover. This branch stays free of wire protocol changes.

### 2.3 Undo

Before a move is sent, the commander records where each window is now: its
session, its workspace, and the pane above it in that workspace (else the
one below it). When the move's answer lands, the inverse moves are pushed
onto `navigatorState.undo`, built from `Moved`, so a partial move undoes only
what moved. `u` in commander mode pops the newest and runs it through the
same mover. An undo is not itself recorded. There is no redo.

| Move | Inverse |
|------|---------|
| pane, anywhere | back to its session and workspace, under the pane that was above it (`side: down`), else over the pane that was below it (`side: up`), else into the workspace alone |
| workspace reorder to order O over numbers E | `set-workspace-order` with P, where `P[index(E, O[i])] = E[i]` |
| workspace into another session or workspace | each moved pane back to the workspace number it left |

The stack belongs to the open navigator and goes when it closes. Outside
the navigator the tree it recorded against can change, and an undo then
could move a pane the person has since put somewhere on purpose. It holds
the last 20 moves. Undo is best effort: when a recorded neighbour has gone,
the pane goes back to its workspace without it.

A partial move says so: `Moved 1 of 2 panes, then failed: ...`.

`u` is bound only in commander mode, and only outside the search line. The
navigator's list keys do not use it.

## 3. BDD Scenarios

```gherkin
Scenario: Undo puts a moved pane back where it was
  Given pane "build" is first in workspace 1, above "logs"
  When the commander moves "build" into workspace 2
  And the person presses "u"
  Then "build" is moved to workspace 1 of its session, over "logs"

Scenario: Undo reverses a workspace reorder
  Given workspaces 1, 2 and 3
  When workspace 1 is reordered after workspace 3
  And the person presses "u"
  Then set-workspace-order is sent with [3, 1, 2]

Scenario: Undo of a cross-session move uses the window's new id
  Given the destination reports the moved pane as "p1b"
  When the person presses "u"
  Then "p1b" is moved from the destination session back to its own

Scenario: A partial move says so and undoes only what moved
  Given a workspace of two panes, and the second move fails
  Then the notice reads "Moved 1 of 2 panes, then failed"
  And undo moves back only the first pane

Scenario: Nothing to undo
  Given no move has been made since the navigator opened
  When the person presses "u"
  Then the notice reads "Nothing to undo"

Scenario: A cross-session move placed beside a pane uses the returned id
  Given move-window to another session returns window_id "p1b"
  Then the beside call that follows names "p1b"
```
