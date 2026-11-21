---
id: 2
title: Commander refreshes the attached session when the daemon's state lands
kind: AR
also: [UI]
status: accepted
date: 2026-11-22
---

# Decision Record 0002: Refresh the attached session on state sync while the navigator is open

## 1. Context & Problem Statement

Bug 2 in issue #2309. After a commander move, `NavigatorCmdDoneMsg` rebuilt
`m.navigator.sessions` from `m.navigatorSessions()`. The attached session in
that tree is built from `m.Windows`, and the daemon's state sync for the move
has not reached this client yet when the verb's answer lands. So the tree is
rebuilt from the old windows. `navigatorLoad()` then reads every session
except the current one, and nothing rebuilt the tree when the state sync did
land. The moved pane stayed in its old workspace in the tree until the
navigator was closed and opened again.

## 2. Decision

When a `StateSyncMsg` is applied while the navigator is open, the attached
session's entry in `m.navigator.sessions` is rebuilt from the windows that
the sync just applied (`navigatorRefreshCurrent`). The other sessions keep
what the detail load read. Both panels keep their cursor on the row they were
on, by row key, so the person's place in either panel does not jump.

A state sync for a move that leaves this session also drops the pane from
the attached session. The detail load started by `NavigatorCmdDoneMsg` reads
the destination session fresh from its daemon, so the pane appears there.

Rejected: delaying `NavigatorCmdDoneMsg` until the sync arrives. The verb's
answer and the sync travel on different connections, and a move that changes
nothing in this session (foreign to foreign) has no sync to wait for.

## 3. BDD Scenarios

```gherkin
Scenario: The moved pane shows in its new workspace once the daemon's state lands
  Given the navigator is open on the attached session
  And pane "window-0002" is listed in workspace 1
  When a commander move finishes before the daemon's state arrives
  And the daemon's state then arrives with "window-0002" in workspace 2
  Then the navigator lists "window-0002" in workspace 2

Scenario: The cursor stays on its row when the state lands
  Given the left panel's cursor is on pane "window-0001"
  When the daemon's state arrives and rows above it change
  Then the left panel's cursor is still on pane "window-0001"
```
