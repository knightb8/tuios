---
id: 4
title: Commander shows where a move lands, and each session's workspace room
kind: UI
also: [CP]
status: accepted
date: 2026-11-22
---

# Decision Record 0004: Inline ghost rows and workspace capacity (Option A of #2309)

## 1. Context & Problem Statement

The only account of what `m` would do was one line of text (DR-0003). A
person had to turn "Move 'build' under 'logs' (s2 · w2)" back into a place
in the tree. Nothing said a session had no room for another workspace until
the daemon refused the move.

Two facts from the daemon shape this:

- A session's workspace bound is its own: `SessionState.workspaceBound()`,
  `NumWorkspaces`, 9 unless configured. `session-info` reports it as
  `num_workspaces`.
- `set-workspace-order` renumbers: a workspace's number is its position.

## 2. Decision

### 2.1 Capacity on session headers (commander only)

A session row shows `N/B ws`, N the workspaces that hold a pane or a name
and B the session's bound. At the bound it reads `B/B FULL` in the warning
ink. B is `navSession.Bound`, read from `session-info` by the detail load
and from `m.NumWorkspaces` for the attached session. Until a foreign
session's load lands, B falls back to this client's `NumWorkspaces`, else 9.

### 2.2 Workspace onto another session takes a new workspace

**Behaviour change.** Dropping a workspace onto another session's header
used to move its panes into that session's first workspace, merging them
with what was there. It now moves them into the session's first free
workspace number, so the workspace arrives as a workspace. When the session
has no free number the move is invalid
(`Session 's2' is full (9/9 workspaces)`) and `m` does nothing. Dropping a
workspace onto a workspace or a pane of another session still merges into
that workspace, as before.

`navMoveTarget` works out the destination workspace once, and the preview,
the ghost and the move all read it, so they cannot disagree.

### 2.3 The ghost row

While a move is under the cursors, the inactive panel (the one holding the
target cursor) draws one extra line where the item lands. The source row is
drawn dimmed there, as leaving.

| Move | Ghost after | Ghost text |
|------|-------------|------------|
| pane onto pane | the target pane | `+ ↳ build (move)` |
| pane onto workspace | the workspace's last row | `+ ↳ build (move)` |
| pane onto session | the landing workspace's last row | `+ ↳ build (move)` |
| workspace reorder | the target workspace's last row | `↳ w1 -> w2: name` |
| workspace onto workspace or pane, other session | that workspace's last row | `+ ↳ w2 (3 panes) (move)` |
| workspace onto session | the session's last row | `+ workspace 4 (3 panes, from w2)` |
| workspace onto a full session | the session header (the target cursor), so it is in view | `✕ full (9/9 workspaces)`, warning ink |

The ghost is drawn, not listed: `navigatorRows()` is unchanged, so cursor
indices, mouse hits and the cursor-keeping of DR-0002 are untouched. When
the ghost would push the target cursor's row out of the panel, the panel
scrolls one line for the frame. A ghost whose row is outside the drawn
window is not drawn. The `[m]` line still says what the move does.

Not drawn while a search is in force: the list is then flat.

## 3. BDD Scenarios

```gherkin
Scenario: Session headers show their workspace room
  Given session "s1" uses workspaces 1 and 2 of 9
  And session "s3" uses all 9
  When commander mode is on
  Then the "s1" row reads "2/9 ws"
  And the "s3" row reads "9/9 FULL"

Scenario: A pane dropped on a pane lands under it
  Given the active cursor is on pane "build" and the other on pane "logs"
  Then the other panel draws "+ ↳ build (move)" right under "logs"
  And the "build" row is dimmed there

Scenario: Reordering shows the number the workspace lands on
  Given the active cursor is on workspace 1 and the other on workspace 2 of the same session
  Then the ghost reads "↳ w1 -> w2" after workspace 2's last row

Scenario: A workspace dropped on another session arrives as a new workspace
  Given session "s2" uses workspace 1 only
  When workspace 2 of "s1" is dropped on the "s2" header
  Then the preview reads "... into session 's2' as w2"
  And the ghost "+ workspace 2 (1 pane, from w2)" follows the last row of "s2"

Scenario: A full session refuses a new workspace before the daemon is asked
  Given session "s3" uses all 9 workspaces
  When workspace 2 of "s1" is dropped on the "s3" header
  Then the preview is invalid and reads "full (9/9 workspaces)"
  And the ghost reads "✕ full (9/9 workspaces)"
```
