package app

import (
	"testing"

	"github.com/Gaurav-Gosain/tuios/internal/session"
)

// navPaneWorkspace is the workspace the navigator lists pane id in, in the
// attached session, or 0 when it does not list it there.
func navPaneWorkspace(m *OS, id string) int {
	for _, s := range m.navigator.sessions {
		if !s.Current {
			continue
		}
		for _, p := range s.Panes {
			if p.ID == id {
				return p.Workspace
			}
		}
	}
	return 0
}

// TestNavigatorRefreshesAfterMoveStateSync is DR-0002: the verb's answer
// lands before the daemon's state, so the tree it rebuilds is stale, and the
// state that follows has to refresh it.
func TestNavigatorRefreshesAfterMoveStateSync(t *testing.T) {
	m := splitOS(t)
	m.SessionName = "work"
	split(m, "window-0001", 0)
	m.OpenNavigator()
	defer m.CloseNavigator()
	m.NavigatorToggleCommander()

	if ws := navPaneWorkspace(m, "window-0002"); ws != 1 {
		t.Fatalf("before the move window-0002 is listed in workspace %d, want 1", ws)
	}
	before, _ := m.navigatorSelectedKey()

	// The verb answers first, while m.Windows still holds the old state.
	m.Update(NavigatorCmdDoneMsg{Notice: "Moved pane"})

	state := &session.SessionState{
		Name:             "work",
		CurrentWorkspace: 1,
		AutoTiling:       true,
		FocusedWindowID:  "window-0001",
		WorkspaceFocus:   map[int]string{},
		Version:          99,
		Windows: []session.WindowState{
			{ID: "window-0001", PTYID: "pty-1", Workspace: 1, Width: 200, Height: 60},
			{ID: "window-0002", PTYID: "pty-2", Workspace: 2, Width: 200, Height: 60},
		},
	}
	m.Update(StateSyncMsg{State: state})

	if ws := navPaneWorkspace(m, "window-0002"); ws != 2 {
		t.Fatalf("after the state lands window-0002 is listed in workspace %d, want 2", ws)
	}
	if after, _ := m.navigatorSelectedKey(); after != before {
		t.Errorf("cursor moved from row %q to %q", before, after)
	}
}
