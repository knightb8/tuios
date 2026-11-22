package app

import (
	"encoding/json"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/Gaurav-Gosain/tuios/internal/jsonx"
	"github.com/Gaurav-Gosain/tuios/internal/plural"
)

// navUndoDepth is how many moves the commander can undo.
const navUndoDepth = 20

// navMove is one commander move as a value: which windows go where, or a
// reorder of a session's workspaces. The commander builds it and a navMover
// carries it out, so the commander never names a daemon verb (DR-0005).
type navMove struct {
	// Host is the machine of both sessions. Empty is the attached one.
	Host        string
	FromSession string
	ToSession   string
	// Windows are the windows to move, in order.
	Windows []string
	// Workspace is the landing workspace in ToSession.
	Workspace int
	// Beside, when set, places the one window next to this pane of
	// ToSession, on Side.
	Beside string
	Side   string
	// Order, when set, makes the move a reorder of FromSession's workspaces
	// (set-workspace-order) instead of a window move.
	Order []int
}

// navMoveResult is what a move did: the windows that moved, by the ids
// their new session knows them by, in the order of navMove.Windows. A move
// that failed part way lists the ones that moved before it.
type navMoveResult struct {
	Moved []string
}

// navMover carries out a commander move. It runs off the UI goroutine.
type navMover interface {
	Move(mv navMove) (navMoveResult, error)
}

// navComposedMover makes a move from the verbs every supported daemon has:
// move-window and set-workspace-order. call is one verb call on a
// connection to the sessions' daemon.
type navComposedMover struct {
	call func(verb string, params map[string]any) (json.RawMessage, error)
}

// Move carries out mv. A window placed beside a pane of another session moves
// there first, then beside the pane by the id the move returned. That
// placement is best effort: the window has moved when it fails.
func (c navComposedMover) Move(mv navMove) (navMoveResult, error) {
	var res navMoveResult
	if mv.Order != nil {
		_, err := c.call("set-workspace-order", map[string]any{"session": mv.FromSession, "order": mv.Order})
		return res, err
	}
	for _, w := range mv.Windows {
		id := w
		var err error
		if mv.Beside != "" && mv.FromSession == mv.ToSession {
			_, err = c.call("move-window", map[string]any{
				"session": mv.FromSession, "window": w, "beside": mv.Beside, "side": mv.Side,
			})
		} else {
			params := map[string]any{"session": mv.FromSession, "window": w, "workspace": mv.Workspace}
			if mv.FromSession != mv.ToSession {
				params["to_session"] = mv.ToSession
			}
			var raw json.RawMessage
			raw, err = c.call("move-window", params)
			if err == nil {
				var out struct {
					ID string `json:"window_id"`
				}
				if jsonx.Unmarshal(raw, &out) == nil && out.ID != "" {
					id = out.ID
				}
				if mv.Beside != "" {
					_, _ = c.call("move-window", map[string]any{
						"session": mv.ToSession, "window": id, "beside": mv.Beside, "side": mv.Side,
					})
				}
			}
		}
		if err != nil {
			return res, err
		}
		res.Moved = append(res.Moved, id)
	}
	return res, nil
}

// navDialMover is the navigator's default mover: it dials the sessions'
// daemon for each move and composes it from the existing verbs.
type navDialMover struct {
	build string
}

// Move dials mv.Host and carries out mv on that connection.
func (d navDialMover) Move(mv navMove) (navMoveResult, error) {
	c, err := dialSessionDaemon(mv.Host, d.build)
	if err != nil {
		return navMoveResult{}, err
	}
	defer func() { _ = c.Close() }()
	return navComposedMover{call: func(verb string, params map[string]any) (json.RawMessage, error) {
		return c.Call(verb, params)
	}}.Move(mv)
}

// navDefaultMover is the mover a navigator opens with.
func (m *OS) navDefaultMover() navMover {
	build := ""
	if m.DaemonClient != nil {
		build = m.DaemonClient.ClientVersion()
	}
	return navDialMover{build: build}
}

// navMoverInUse is the open navigator's mover.
func (m *OS) navMoverInUse() navMover {
	if m.navigator.mover == nil {
		m.navigator.mover = m.navDefaultMover()
	}
	return m.navigator.mover
}

// navUndo is one undo: the moves that put a commander move back, and what
// the move did, for the notice.
type navUndo struct {
	Label string
	Moves []navMove
}

// navPlace is where a window was before a move: its session, its workspace,
// and its neighbours there, above and below, in the strip order.
type navPlace struct {
	session      string
	workspace    int
	above, below string
}

// navUndoPlan is what a move's undo is built from: the places of the windows
// before the move, and for a reorder the workspace numbers it spanned.
type navUndoPlan struct {
	label    string
	from     map[string]navPlace
	existing []int
}

// inverse is the undo of mv, given what it did. A partial move undoes only
// what moved. ok is false when nothing moved.
func (p navUndoPlan) inverse(mv navMove, res navMoveResult, err error) (navUndo, bool) {
	u := navUndo{Label: p.label}
	if mv.Order != nil {
		if err != nil || len(p.existing) != len(mv.Order) {
			return u, false
		}
		// After the reorder the workspace mv.Order[i] holds number
		// existing[i]; it goes back to the number it had.
		back := make([]int, len(p.existing))
		for i, ws := range mv.Order {
			back[slices.Index(p.existing, ws)] = p.existing[i]
		}
		u.Moves = []navMove{{Host: mv.Host, FromSession: mv.FromSession, ToSession: mv.FromSession, Order: back}}
		return u, true
	}
	if len(res.Moved) == 0 {
		return u, false
	}
	if len(mv.Windows) == 1 {
		pl := p.from[mv.Windows[0]]
		back := navMove{Host: mv.Host, FromSession: mv.ToSession, ToSession: pl.session, Windows: res.Moved, Workspace: pl.workspace}
		switch {
		case pl.above != "":
			back.Beside, back.Side = pl.above, "down"
		case pl.below != "":
			back.Beside, back.Side = pl.below, "up"
		}
		u.Moves = []navMove{back}
		return u, true
	}
	pl := p.from[mv.Windows[0]]
	u.Moves = []navMove{{Host: mv.Host, FromSession: mv.ToSession, ToSession: pl.session, Windows: res.Moved, Workspace: pl.workspace}}
	return u, true
}

// navBuildMove is the move under the two cursors, with its undo plan. ok is
// false when there is none; NavigatorMovePreview says why.
func (m *OS) navBuildMove(label string) (navMove, navUndoPlan, bool) {
	rows := m.navigatorRows()
	a, o := m.navActiveList().Cursor, m.navOtherList().Cursor
	if a < 0 || a >= len(rows) || o < 0 || o >= len(rows) {
		return navMove{}, navUndoPlan{}, false
	}
	src, dst := rows[a], rows[o]
	srcSess, dstSess := &m.navigator.sessions[src.Session], &m.navigator.sessions[dst.Session]
	ws, ok := m.navMoveTarget(src, dst)
	if !ok {
		return navMove{}, navUndoPlan{}, false
	}
	mv := navMove{Host: srcSess.Host, FromSession: srcSess.Name, ToSession: dstSess.Name, Workspace: ws}
	plan := navUndoPlan{label: label, from: map[string]navPlace{}}
	switch src.Kind {
	case navRowPane:
		mv.Windows = []string{srcSess.Panes[src.Pane].ID}
		if dst.Kind == navRowPane {
			mv.Beside, mv.Side = dstSess.Panes[dst.Pane].ID, "down"
		}
	case navRowWorkspace:
		if src.Session == dst.Session && dst.Kind == navRowWorkspace {
			plan.existing = srcSess.workspaces()
			mv.Order = navReorderOrder(plan.existing, src.Workspace, dst.Workspace)
			return mv, plan, true
		}
		for _, p := range srcSess.Panes {
			if p.Workspace == src.Workspace {
				mv.Windows = append(mv.Windows, p.ID)
			}
		}
	default:
		return navMove{}, navUndoPlan{}, false
	}
	for _, id := range mv.Windows {
		plan.from[id] = srcSess.placeOf(id)
	}
	return mv, plan, len(mv.Windows) > 0
}

// placeOf is where window id is in the session now.
func (s *navSession) placeOf(id string) navPlace {
	pl := navPlace{session: s.Name}
	i := slices.IndexFunc(s.Panes, func(p navPane) bool { return p.ID == id })
	if i < 0 {
		return pl
	}
	pl.workspace = s.Panes[i].Workspace
	for j := i - 1; j >= 0; j-- {
		if s.Panes[j].Workspace == pl.workspace {
			pl.above = s.Panes[j].ID
			break
		}
	}
	if pl.above == "" {
		for j := i + 1; j < len(s.Panes); j++ {
			if s.Panes[j].Workspace == pl.workspace {
				pl.below = s.Panes[j].ID
				break
			}
		}
	}
	return pl
}

// navMoveFailure is the notice for a move that failed: how far it got.
func navMoveFailure(mv navMove, res navMoveResult, err error) string {
	switch {
	case mv.Order != nil:
		return fmt.Sprintf("Reorder failed: %v", err)
	case len(mv.Windows) > 1 && len(res.Moved) > 0:
		return fmt.Sprintf("Moved %d of %s, then failed: %v", len(res.Moved), plural.Count(len(mv.Windows), "pane"), err)
	}
	return fmt.Sprintf("Move failed: %v", err)
}

// NavigatorMoveItem moves the selected pane or workspace from the active panel
// to the target location highlighted in the other panel, and records how to
// undo it (DR-0005).
func (m *OS) NavigatorMoveItem() tea.Cmd {
	if !m.navCommander() {
		return nil
	}
	preview, valid := m.NavigatorMovePreview()
	if !valid {
		if preview != "" {
			m.navigator.cmdNotice = preview
			m.MarkAllDirty()
		}
		return nil
	}
	done := navMoveTense(preview, false)
	mv, plan, ok := m.navBuildMove(done)
	if !ok {
		return nil
	}
	m.navigator.cmdNotice = navMoveTense(preview, true)
	m.MarkAllDirty()
	mover := m.navMoverInUse()
	return func() tea.Msg {
		res, err := mover.Move(mv)
		msg := NavigatorCmdDoneMsg{Notice: done, Err: err}
		if err != nil {
			msg.Notice = navMoveFailure(mv, res, err)
		}
		if u, ok := plan.inverse(mv, res, err); ok {
			msg.Undo = &u
		}
		return msg
	}
}

// NavigatorUndo puts the newest commander move back, through the same mover.
// An undo is not itself recorded.
func (m *OS) NavigatorUndo() tea.Cmd {
	if !m.navCommander() {
		return nil
	}
	nav := &m.navigator
	n := len(nav.undo)
	m.MarkAllDirty()
	if n == 0 {
		nav.cmdNotice = "Nothing to undo"
		return nil
	}
	u := nav.undo[n-1]
	nav.undo = nav.undo[:n-1]
	nav.cmdNotice = "Undoing: " + u.Label + "…"
	mover := m.navMoverInUse()
	return func() tea.Msg {
		for _, mv := range u.Moves {
			if _, err := mover.Move(mv); err != nil {
				return NavigatorCmdDoneMsg{Notice: fmt.Sprintf("Undo failed: %v", err), Err: err}
			}
		}
		return NavigatorCmdDoneMsg{Notice: "Undid: " + u.Label}
	}
}

// NavigatorCanUndo reports whether u has a move to put back.
func (m *OS) NavigatorCanUndo() bool { return len(m.navigator.undo) > 0 }

// navPushUndo records an undo, keeping the newest navUndoDepth.
func (m *OS) navPushUndo(u navUndo) {
	m.navigator.undo = append(m.navigator.undo, u)
	if extra := len(m.navigator.undo) - navUndoDepth; extra > 0 {
		m.navigator.undo = slices.Delete(m.navigator.undo, 0, extra)
	}
}
