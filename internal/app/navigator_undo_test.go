package app

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// fakeMover records the moves it is given and answers them as told.
type fakeMover struct {
	moves []navMove
	// rename maps a window id to the id the destination reports.
	rename map[string]string
	// failAt fails the window at this index of a move's Windows; -1 never.
	failAt int
}

func (f *fakeMover) Move(mv navMove) (navMoveResult, error) {
	f.moves = append(f.moves, mv)
	var res navMoveResult
	for i, w := range mv.Windows {
		if i == f.failAt {
			return res, errors.New("boom")
		}
		if n, ok := f.rename[w]; ok {
			w = n
		}
		res.Moved = append(res.Moved, w)
	}
	return res, nil
}

// undoOS is a commander over two sessions with a fake mover. Rows:
//
//	0 s1   1 w1  2 build  3 logs   4 w2  5 srv   6 w3  7 x
//	8 s2   9 w1  10 q1
func undoOS(t *testing.T) (*OS, *fakeMover) {
	t.Helper()
	m := newNarrowOS(t, 140, 60)
	m.OpenNavigator()
	t.Cleanup(m.CloseNavigator)
	m.navigator.sessions = []navSession{
		{Name: "s1", Title: "s1", Current: true, Bound: 9, Panes: []navPane{
			{ID: "p1", Name: "build", Workspace: 1},
			{ID: "p2", Title: "logs", Workspace: 1},
			{ID: "p3", Title: "srv", Workspace: 2},
			{ID: "p4", Title: "x", Workspace: 3},
		}},
		{Name: "s2", Title: "s2", Bound: 9, Panes: []navPane{{ID: "q1", Title: "q1", Workspace: 1}}},
	}
	f := &fakeMover{failAt: -1}
	m.navigator.mover = f
	m.NavigatorToggleCommander()
	return m, f
}

// run runs a command and feeds its message back, as Bubble Tea would.
func runNavCmd(t *testing.T, m *OS, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	m.Update(cmd())
}

func moveAndUndo(t *testing.T, m *OS, src, dst int) {
	t.Helper()
	m.NavigatorSelect(src)
	m.navigator.rightList.Cursor = dst
	runNavCmd(t, m, m.NavigatorMoveItem())
	runNavCmd(t, m, m.NavigatorUndo())
}

// hasUndoHint reports whether the footer offers u.
func hasUndoHint(m *OS) bool {
	for _, h := range m.navigatorHints() {
		if h.Key == "u" {
			return true
		}
	}
	return false
}

func TestNavigatorUndoPaneMove(t *testing.T) {
	m, f := undoOS(t)
	if hasUndoHint(m) {
		t.Error("the footer offers u before any move")
	}
	m.NavigatorSelect(2) // build into w2
	m.navigator.rightList.Cursor = 4
	runNavCmd(t, m, m.NavigatorMoveItem())
	if !hasUndoHint(m) {
		t.Error("the footer does not offer u after a move")
	}
	runNavCmd(t, m, m.NavigatorUndo())
	if n := m.NavigatorCmdNotice(); !strings.HasPrefix(n, "Undid: Moved 'build'") {
		t.Errorf("notice after undo = %q", n)
	}
	want := navMove{FromSession: "s1", ToSession: "s1", Windows: []string{"p1"}, Workspace: 1, Beside: "p2", Side: "up"}
	if got := f.moves[len(f.moves)-1]; !navMoveEqual(got, want) {
		t.Errorf("undo = %+v, want %+v", got, want)
	}
}

func TestNavigatorUndoReorder(t *testing.T) {
	m, f := undoOS(t)
	moveAndUndo(t, m, 1, 6) // w1 after w3
	if got := f.moves[0].Order; !slices.Equal(got, []int{2, 3, 1}) {
		t.Fatalf("reorder sent %v, want [2 3 1]", got)
	}
	if got := f.moves[1].Order; !slices.Equal(got, []int{3, 1, 2}) {
		t.Errorf("undo sent %v, want [3 1 2]", got)
	}
}

func TestNavigatorUndoCrossSessionUsesNewID(t *testing.T) {
	m, f := undoOS(t)
	f.rename = map[string]string{"p3": "p3b"}
	moveAndUndo(t, m, 5, 9) // srv into s2 w1
	want := navMove{FromSession: "s2", ToSession: "s1", Windows: []string{"p3b"}, Workspace: 2}
	if got := f.moves[1]; !navMoveEqual(got, want) {
		t.Errorf("undo = %+v, want %+v", got, want)
	}
}

func TestNavigatorPartialMoveUndoesWhatMoved(t *testing.T) {
	m, f := undoOS(t)
	f.failAt = 1
	m.NavigatorSelect(1) // w1: build, logs
	m.navigator.rightList.Cursor = 9
	runNavCmd(t, m, m.NavigatorMoveItem())
	if n := m.NavigatorCmdNotice(); !strings.Contains(n, "Moved 1 of 2 panes, then failed") {
		t.Errorf("notice = %q", n)
	}
	f.failAt = -1
	runNavCmd(t, m, m.NavigatorUndo())
	if got := f.moves[1].Windows; !slices.Equal(got, []string{"p1"}) {
		t.Errorf("undo moved %v, want only p1", got)
	}
}

func TestNavigatorNothingToUndo(t *testing.T) {
	m, _ := undoOS(t)
	if cmd := m.NavigatorUndo(); cmd != nil {
		t.Error("undo with nothing recorded returned a command")
	}
	if n := m.NavigatorCmdNotice(); n != "Nothing to undo" {
		t.Errorf("notice = %q", n)
	}
}

func TestNavigatorUndoIsNotRecorded(t *testing.T) {
	m, f := undoOS(t)
	moveAndUndo(t, m, 2, 4)
	if cmd := m.NavigatorUndo(); cmd != nil {
		t.Errorf("a second undo found something to undo; moves %+v", f.moves)
	}
}

// TestComposedMoverBesideUsesReturnedID is DR-0005's last scenario.
func TestComposedMoverBesideUsesReturnedID(t *testing.T) {
	var calls []map[string]any
	mover := navComposedMover{call: func(verb string, params map[string]any) (json.RawMessage, error) {
		params["verb"] = verb
		calls = append(calls, params)
		if params["to_session"] != nil {
			return json.RawMessage(`{"window_id":"p1b"}`), nil
		}
		return json.RawMessage(`{}`), nil
	}}
	res, err := mover.Move(navMove{FromSession: "s1", ToSession: "s2", Windows: []string{"p1"}, Workspace: 1, Beside: "q1", Side: "down"})
	if err != nil || !slices.Equal(res.Moved, []string{"p1b"}) {
		t.Fatalf("Move = %+v, %v", res, err)
	}
	if len(calls) != 2 || calls[1]["window"] != "p1b" || calls[1]["beside"] != "q1" {
		t.Errorf("calls = %+v, want a beside call naming p1b", calls)
	}
}

func navMoveEqual(a, b navMove) bool {
	return a.Host == b.Host && a.FromSession == b.FromSession && a.ToSession == b.ToSession &&
		slices.Equal(a.Windows, b.Windows) && a.Workspace == b.Workspace &&
		a.Beside == b.Beside && a.Side == b.Side && slices.Equal(a.Order, b.Order)
}
