package app

import (
	"strings"
	"testing"

	"github.com/Gaurav-Gosain/tuios/internal/overlay"
	"github.com/charmbracelet/x/ansi"
)

// ghostOS is DR-0004's fixture. Rows, with every session open:
//
//	0 s1        1 w1  2 build  3 logs  4 w2  5 srv
//	6 s2        7 w1  8 q1
//	9 s3        10..27 nine workspaces of one pane each
func ghostOS(t *testing.T) *OS {
	t.Helper()
	m := newNarrowOS(t, 140, 60)
	m.OpenNavigator()
	t.Cleanup(m.CloseNavigator)
	full := navSession{Name: "s3", Bound: 9}
	for ws := 1; ws <= 9; ws++ {
		full.Panes = append(full.Panes, navPane{ID: "r" + string(rune('0'+ws)), Title: "r", Workspace: ws})
	}
	m.navigator.sessions = []navSession{
		{Name: "s1", Title: "s1", Current: true, Bound: 9, WorkspaceNames: map[int]string{2: "tools"}, Panes: []navPane{
			{ID: "p1", Name: "build", Workspace: 1},
			{ID: "p2", Title: "logs", Workspace: 1},
			{ID: "p3", Title: "srv", Workspace: 2},
		}},
		{Name: "s2", Title: "s2", Bound: 9, Panes: []navPane{{ID: "q1", Title: "q1", Workspace: 1}}},
		full,
	}
	m.NavigatorToggleCommander()
	if n := len(m.navigatorRows()); n != 28 {
		t.Fatalf("fixture has %d rows, want 28", n)
	}
	return m
}

func ghostAt(t *testing.T, m *OS, src, dst int) navGhost {
	t.Helper()
	m.NavigatorSelect(src)
	m.navigator.rightList.Cursor = dst
	g, ok := m.navMoveGhost()
	if !ok {
		t.Fatalf("no ghost for %d onto %d", src, dst)
	}
	return g
}

func TestNavigatorGhostRows(t *testing.T) {
	cases := []struct {
		name       string
		src, dst   int
		after, dim int
		text       string
		blocked    bool
	}{
		{"pane onto pane", 2, 3, 3, 2, "+ ↳ build (move)", false},
		{"pane onto workspace", 2, 7, 8, 2, "+ ↳ build (move)", false},
		{"pane onto session", 2, 6, 8, 2, "+ ↳ build (move)", false},
		{"workspace reorder", 1, 4, 5, 1, "↳ w1 -> w2", false},
		{"workspace onto workspace", 4, 7, 8, 4, "+ ↳ w2 (1 pane) (move)", false},
		{"workspace onto session", 4, 6, 8, 4, "+ workspace 2 (1 pane, from w2)", false},
		{"workspace onto full session", 4, 9, 9, -1, "✕ full (9/9 workspaces)", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := ghostOS(t)
			g := ghostAt(t, m, c.src, c.dst)
			if g.After != c.after || g.Dim != c.dim || g.Blocked != c.blocked || !strings.Contains(g.Text, c.text) {
				t.Errorf("ghost = %+v, want after %d dim %d blocked %v text %q", g, c.after, c.dim, c.blocked, c.text)
			}
		})
	}
}

func TestNavigatorWorkspaceOntoSessionTakesAFreeWorkspace(t *testing.T) {
	m := ghostOS(t)
	m.NavigatorSelect(4)
	m.navigator.rightList.Cursor = 6
	prev, valid := m.NavigatorMovePreview()
	if !valid || !strings.Contains(prev, "as w2") {
		t.Errorf("preview = %q (valid %v), want a valid move into s2 as w2", prev, valid)
	}
	rows := m.navigatorRows()
	if ws, ok := m.navMoveTarget(rows[4], rows[6]); !ok || ws != 2 {
		t.Errorf("target workspace = %d (%v), want 2", ws, ok)
	}

	m.navigator.rightList.Cursor = 9
	prev, valid = m.NavigatorMovePreview()
	if valid || !strings.Contains(prev, "full (9/9 workspaces)") {
		t.Errorf("preview onto a full session = %q (valid %v), want invalid and full", prev, valid)
	}
}

func TestNavigatorSessionCapacityBadge(t *testing.T) {
	m := ghostOS(t)
	pal := m.overlayUI()
	rows := m.navigatorRows()
	row := func(i int) string {
		return ansi.Strip(strings.Join(m.navigatorItem(rows[i], overlay.RowState{}, 80, pal), ""))
	}
	if r := row(0); !strings.Contains(r, "2/9 ws") {
		t.Errorf("s1 row %q should read 2/9 ws", r)
	}
	if r := row(9); !strings.Contains(r, "9/9 FULL") {
		t.Errorf("s3 row %q should read 9/9 FULL", r)
	}
}

func TestNavigatorGhostIsDrawnWithoutMovingCursors(t *testing.T) {
	m := ghostOS(t)
	m.NavigatorSelect(2)
	m.navigator.rightList.Cursor = 3
	out, _, _ := m.renderNavigator()
	if !strings.Contains(ansi.Strip(out), "↳ build (move)") {
		t.Errorf("the other panel does not draw the ghost:\n%s", ansi.Strip(out))
	}
	if m.navigator.list.Cursor != 2 || m.navigator.rightList.Cursor != 3 || len(m.navigatorRows()) != 28 {
		t.Errorf("drawing the ghost moved a cursor or a row")
	}
}
