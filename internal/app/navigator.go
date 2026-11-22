package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/Gaurav-Gosain/tuios/internal/config"
	"github.com/Gaurav-Gosain/tuios/internal/federation"
	"github.com/Gaurav-Gosain/tuios/internal/jsonx"
	"github.com/Gaurav-Gosain/tuios/internal/listnav"
	"github.com/Gaurav-Gosain/tuios/internal/plural"
	"github.com/Gaurav-Gosain/tuios/internal/session"
	"github.com/Gaurav-Gosain/tuios/internal/terminal"
	"github.com/Gaurav-Gosain/tuios/internal/testknob"
	"github.com/Gaurav-Gosain/tuios/internal/textedit"
	"github.com/Gaurav-Gosain/tuios/pkg/fuzzy"
)

// The pane navigator, after tmux's choose-tree and fzf-pane-switch.
//
// The choose_tree action opens a full-screen overlay: a tree of sessions,
// their workspaces and their panes, on this machine and on the machines in
// [hosts], beside a preview of the highlighted pane. Typing after / filters
// the panes by their name, title, folder, running command and screen text.
// Enter goes to the highlighted row: it switches the session, the workspace
// and the pane.
//
// What it reads, and when. The tree opens at once from what this client
// already holds: the attached session's panes and the rail's cached listing of
// the others. One command then asks each daemon for the rest (each pane's
// folder and the last navTextLines lines of its screen) off the UI goroutine,
// and the rows fill in when it answers. Nothing is kept once the navigator
// closes, so there is no index to keep up to date.
//
// The navigator is the person's own client, so it reads their panes with the
// person's own connection. The CLI form, list-windows --all --text, reads the
// same text through capture-pane, under that verb's grants.

// navTextLines is how many of a pane's last lines are searched and previewed.
const navTextLines = 40

// navMaxCaptures caps the panes whose text one load reads, across every
// session and machine.
const navMaxCaptures = 150

// navCallTimeout bounds one verb call of a load. navLoadBudget bounds the
// whole load: a machine that is slow to answer costs its own rows and not the
// rest.
const (
	navCallTimeout = 2 * time.Second
	navLoadBudget  = 8 * time.Second
)

// navPane is one pane in the navigator.
type navPane struct {
	ID         string
	Name       string
	Title      string
	Command    string
	Cwd        string
	Workspace  int
	Focused    bool
	AgentState string
	// Cmdline is the command line running in the pane, when its shell
	// marks its commands (OSC 133). The row reads an ssh target from it.
	Cmdline string
	// DoneSeen says a finished agent's pane has been looked at since, so
	// its mark is the resting one. Known for the panes of this machine's
	// sessions. Another machine's panes leave it false, since the seen
	// record is this client's and their listing has no completion count.
	DoneSeen bool
	// Subagents is how many subagents the pane's agent is running, which
	// draws a pane at rest as waiting. Known for the panes of this
	// machine's sessions.
	Subagents int
	// Text is the last lines of the pane's screen, oldest first. For a pane
	// this client draws, the preview reads the live screen instead.
	Text []string
	// lower is Text in lower case, for the search, made once when Text is
	// set rather than on every key and frame.
	lower []string
	// Styled is Text with its colours and attributes, as SGR and printable
	// text only (see navParser). The preview draws it. It is empty for
	// a pane this client draws, whose preview reads the live screen.
	Styled []string
	// TextSkipped says the load did not read the pane's screen, because it
	// had read as many as it reads in one go.
	TextSkipped bool
}

// setText sets the pane's text and the lower case copy the search reads.
func (p *navPane) setText(text []string) {
	p.Text = text
	p.lower = make([]string, len(text))
	for i, t := range text {
		p.lower[i] = strings.ToLower(t)
	}
}

// label is what a preview or notice calls the pane: its display name, else
// its title, else its ID. The tree rows name it the same way (DR-0003).
func (p *navPane) label() string {
	switch {
	case p.Name != "":
		return p.Name
	case p.Title != "":
		return p.Title
	}
	return p.ID
}

// navMoveTense turns a move preview, which reads as a proposal ("Move ...",
// "Reorder ..."), into the notice for a move that is out (inFlight, "Moving
// ...…") or done ("Moved ..."), so the three never read alike (DR-0003).
func navMoveTense(preview string, inFlight bool) string {
	for _, verb := range [][3]string{{"Move ", "Moving ", "Moved "}, {"Reorder ", "Reordering ", "Reordered "}} {
		rest, ok := strings.CutPrefix(preview, verb[0])
		if !ok {
			continue
		}
		if inFlight {
			return verb[1] + rest + "…"
		}
		return verb[2] + rest
	}
	if inFlight {
		return preview + "…"
	}
	return preview
}

// navSession is one session in the navigator.
type navSession struct {
	// Host is the machine the session is on. Empty is the machine this client
	// is attached to.
	Host  string
	Name  string
	Title string
	// Current is the session this client shows.
	Current bool
	// Note says why the session's panes are not listed: its machine is not
	// up, or it did not answer.
	Note           string
	WorkspaceNames map[int]string
	Panes          []navPane
	// Count is how many panes the session has, from the listing, for a
	// session whose panes are not known yet.
	Count int
	// Shell is the base name of the shell the session's panes run, so a
	// pane at its prompt can say what it is running. Empty when the daemon
	// did not say.
	Shell string
	// Bound is how many workspaces the session may have, its daemon's
	// num_workspaces. Zero is not known yet; see navBound.
	Bound int
}

// key is the session's identity in the navigator.
func (s *navSession) key() string { return s.Host + "\x00" + s.Name }

// keepAgentMarks gives each pane of a session the load read on this machine
// the agent state, the seen bit and the subagent count of its row in from,
// the row built from the rail's tree. The tree's reading is this client's:
// it folds in the seen record, an open ask and a finished turn at rest,
// which list-windows does not carry. Taking the load's state instead drew a
// finished pane as unread again once the load landed. A pane from has no row
// for, one made since the navigator opened, keeps what the load read.
func (s *navSession) keepAgentMarks(from *navSession) {
	for i := range s.Panes {
		p := &s.Panes[i]
		for j := range from.Panes {
			if c := &from.Panes[j]; c.ID == p.ID {
				p.AgentState, p.DoneSeen, p.Subagents = c.AgentState, c.DoneSeen, c.Subagents
				break
			}
		}
	}
}

// workspaceLabel is a workspace's number, with its name when it has one.
// indexOffset is the client's base-index shift, applied to the number so the
// navigator reads the same as the dock and the digit keys.
func (s *navSession) workspaceLabel(ws, indexOffset int) string {
	n := strconv.Itoa(ws - indexOffset)
	if name := s.WorkspaceNames[ws]; name != "" {
		return n + " " + name
	}
	return n
}

// workspaces is the workspaces that hold a pane, in order.
func (s *navSession) workspaces() []int {
	var out []int
	for _, p := range s.Panes {
		if !slices.Contains(out, p.Workspace) {
			out = append(out, p.Workspace)
		}
	}
	for ws := range s.WorkspaceNames {
		if !slices.Contains(out, ws) {
			out = append(out, ws)
		}
	}
	slices.Sort(out)
	return out
}

// freeWorkspace is the lowest workspace number in 1..bound that holds no pane
// and no name, and false when the session is full.
func (s *navSession) freeWorkspace(bound int) (int, bool) {
	used := s.workspaces()
	for ws := 1; ws <= bound; ws++ {
		if !slices.Contains(used, ws) {
			return ws, true
		}
	}
	return 0, false
}

// paneCount is how many of the session's panes are on workspace ws.
func (s *navSession) paneCount(ws int) int {
	n := 0
	for _, p := range s.Panes {
		if p.Workspace == ws {
			n++
		}
	}
	return n
}

// navBound is session s's workspace bound: what its daemon said, else this
// client's own, else the daemon's default of 9 (DR-0004).
func (m *OS) navBound(s *navSession) int {
	if s.Bound > 0 {
		return s.Bound
	}
	if m.NumWorkspaces > 0 {
		return m.NumWorkspaces
	}
	return 9
}

// navRowKind is what a navigator row stands for.
type navRowKind int

const (
	navRowSession navRowKind = iota
	navRowWorkspace
	navRowPane
)

// navRow is one row of the list.
type navRow struct {
	Kind      navRowKind
	Session   int
	Workspace int
	Pane      int
	// Snippet is the screen line a search found the pane by, when it was
	// found by its text and not by its name.
	Snippet string
}

// navigatorState is the navigator while it is open.
type navigatorState struct {
	open     bool
	sessions []navSession
	// expanded holds the rows a person opened or closed, by key. A row not
	// in it has its default: all sessions open, and every workspace of an
	// open session open.
	expanded  map[string]bool
	searching bool
	// list is the cursor, the window and the search line's text and caret.
	list listnav.State
	// loading is true while the detail load is out. gen tells its answer
	// from the answer to a navigator since closed.
	loading bool
	gen     uint64
	// cancel stops the load that is out, if one is.
	cancel context.CancelFunc
	// layout is how the list is drawn: config.NavigatorLayoutTree, Flat or
	// Cards.
	layout string
	// typeFirst is set when the navigator opened on the search line
	// (panes.navigator_search). esc with nothing typed then closes it, as
	// esc in the list does.
	typeFirst bool

	// Commander dual-panel state.
	activeSide int           // 0 = Left, 1 = Right
	rightList  listnav.State // independent cursor and scroll for right panel
	cmdNotice  string        // feedback status message
	cmdPrompt  string        // prompt mode, e.g. "new"
}

// NavigatorLoadedMsg is the answer of a detail load.
type NavigatorLoadedMsg struct {
	Gen      uint64
	Sessions []navSession
}

// NavigatorCmdDoneMsg reports the result of a commander action (move, new, close).
type NavigatorCmdDoneMsg struct {
	Notice string
	Err    error
}

// NavigatorOpen reports whether the navigator is up.
func (m *OS) NavigatorOpen() bool { return m.navigator.open }

// NavigatorSearching reports whether the keyboard is in the search line.
func (m *OS) NavigatorSearching() bool { return m.navigator.searching }

// NavigatorTypeFirst reports whether the navigator opened on the search
// line (panes.navigator_search).
func (m *OS) NavigatorTypeFirst() bool { return m.navigator.typeFirst }

// NavigatorQuery is the search typed so far.
func (m *OS) NavigatorQuery() string { return m.navigator.list.Query.String() }

// OpenNavigator is the choose_tree action. It opens the tree on the current
// pane and starts the detail load.
func (m *OS) OpenNavigator() tea.Cmd {
	if m.learnOff(learnNoteSessions) {
		return nil
	}
	m.navigator.gen++
	typeFirst := m.UserConfig != nil && m.UserConfig.Panes.NavigatorSearch
	m.navigator = navigatorState{
		open:      true,
		gen:       m.navigator.gen,
		expanded:  map[string]bool{},
		sessions:  m.navigatorSessions(),
		layout:    m.navigatorLayoutChoice(),
		searching: typeFirst,
		typeFirst: typeFirst,
	}
	m.navigatorCursorToCurrent()
	m.navigator.rightList = m.navigator.list
	m.MarkAllDirty()
	if m.DaemonClient == nil {
		return nil
	}
	m.navigator.loading = true
	return m.navigatorLoad()
}

// navigatorLayoutChoice is the layout the navigator opens in: the one the v
// key last chose on this client, else the configured one.
func (m *OS) navigatorLayoutChoice() string {
	if m.navLayoutPick != "" {
		return m.navLayoutPick
	}
	if m.UserConfig == nil {
		return config.NavigatorLayoutTree
	}
	return m.UserConfig.Panes.NavigatorLayoutInUse()
}

// NavigatorCycleLayout steps the list to the next layout: tree, flat, cards.
// The cursor stays on the row it was on, or on its pane when the tree row it
// was on is not listed in the new layout. This client keeps the choice for
// the next time the navigator opens.
func (m *OS) NavigatorCycleLayout() {
	nav := &m.navigator
	before, had := m.navigatorSelectedKey()
	i := slices.Index(config.NavigatorLayouts, nav.layout)
	nav.layout = config.NavigatorLayouts[(i+1)%len(config.NavigatorLayouts)]
	m.navLayoutPick = nav.layout
	nav.list.Cursor, nav.list.Scroll = 0, 0
	if nav.layout == config.NavigatorLayoutCommander && nav.rightList.Cursor == 0 {
		nav.rightList = nav.list
	}
	switch {
	case had && m.navigatorHasKey(before):
		m.navigatorSelectKey(before)
	case !m.navSearch():
		m.navigatorCursorToCurrent()
	}
	m.MarkAllDirty()
}

// NavigatorLayout is the layout the list is drawn in.
func (m *OS) NavigatorLayout() string { return m.navigator.layout }

// NavigatorCommander reports whether the navigator is in dual-panel commander mode.
func (m *OS) NavigatorCommander() bool { return m.navCommander() }

// navCommander reports whether the navigator is in dual-panel commander mode.
func (m *OS) navCommander() bool {
	return m.navigator.layout == config.NavigatorLayoutCommander
}

// NavigatorToggleCommander toggles commander layout on and off.
func (m *OS) NavigatorToggleCommander() {
	nav := &m.navigator
	if m.navCommander() {
		nav.layout = config.NavigatorLayoutTree
	} else {
		nav.layout = config.NavigatorLayoutCommander
		if nav.rightList.Cursor == 0 && nav.list.Cursor != 0 {
			nav.rightList = nav.list
		}
	}
	m.navLayoutPick = nav.layout
	m.MarkAllDirty()
}

// NavigatorActiveSide reports the active panel in commander mode: 0 for Left, 1 for Right.
func (m *OS) NavigatorActiveSide() int { return m.navigator.activeSide }

// NavigatorSwitchSide toggles the active panel between Left and Right.
func (m *OS) NavigatorSwitchSide() {
	if !m.navCommander() {
		return
	}
	if m.navigator.cmdPrompt == "" && m.navigator.cmdNotice != "" {
		m.navigator.cmdNotice = ""
	}
	m.navigator.activeSide = 1 - m.navigator.activeSide
	m.MarkAllDirty()
}

// navActiveList returns the listnav.State of the active panel.
func (m *OS) navActiveList() *listnav.State {
	if m.navCommander() && m.navigator.activeSide == 1 {
		return &m.navigator.rightList
	}
	return &m.navigator.list
}

// navOtherList returns the listnav.State of the opposite panel.
func (m *OS) navOtherList() *listnav.State {
	if m.navCommander() && m.navigator.activeSide == 0 {
		return &m.navigator.rightList
	}
	return &m.navigator.list
}

// NavigatorCmdNotice returns the current commander feedback notice.
func (m *OS) NavigatorCmdNotice() string { return m.navigator.cmdNotice }

// NavigatorCmdPrompt returns the current commander prompt mode.
func (m *OS) NavigatorCmdPrompt() string { return m.navigator.cmdPrompt }

// NavigatorSetCmdPrompt sets the prompt mode ("new", "close", or "").
func (m *OS) NavigatorSetCmdPrompt(prompt string) {
	prev := m.navigator.cmdPrompt
	m.navigator.cmdPrompt = prompt
	switch prompt {
	case "new":
		m.navigator.cmdNotice = "Create: [s] Session  [w] Workspace  [p] Pane  (esc cancel)"
	case "":
		if prev == "new" || prev == "close" {
			m.navigator.cmdNotice = ""
		}
	}
	m.MarkAllDirty()
}

// navFlat reports whether the list is a list of panes rather than a tree:
// a search is in force, or the layout is flat or cards. A flat list has no
// folds.
func (m *OS) navFlat() bool {
	return m.navSearch() || m.navigator.layout == config.NavigatorLayoutFlat || m.navigator.layout == config.NavigatorLayoutCards
}

// navCards reports whether a pane takes two lines of the list.
func (m *OS) navCards() bool { return m.navigator.layout == config.NavigatorLayoutCards }

// CloseNavigator takes the navigator down and drops what it read.
func (m *OS) CloseNavigator() {
	if !m.navigator.open {
		return
	}
	if m.navigator.cancel != nil {
		m.navigator.cancel()
	}
	m.navigator = navigatorState{gen: m.navigator.gen}
	m.MarkAllDirty()
}

// navigatorCursorToCurrent puts the cursor on the focused pane of the
// current session.
func (m *OS) navigatorCursorToCurrent() {
	for i, r := range m.navigatorRows() {
		if r.Kind != navRowPane {
			continue
		}
		s := &m.navigator.sessions[r.Session]
		if s.Current && s.Panes[r.Pane].Focused {
			m.navigator.list.Cursor = i
			return
		}
	}
}

// navigatorSessions is the tree as this client holds it now: the attached
// session's panes from live state, the other sessions on the attached
// machine from the rail's cached listing, and the sessions of every other
// machine by name only.
func (m *OS) navigatorSessions() []navSession {
	var out []navSession
	current := m.navigatorCurrentSession()
	tree := m.BuildSessionTree()
	seen := false
	for _, n := range tree.Sessions {
		if isRemoteNode(n) {
			continue
		}
		if n.IsCurrent || n.ID == current.Name {
			current.Title = n.Title
			out = append(out, current)
			seen = true
			continue
		}
		s := navSession{Name: n.ID, Title: n.Title, Count: n.WindowCount}
		for _, w := range n.Children {
			// The tree already folded this client's seen record into the
			// node (foreignSessionInput), so the row copies it. Without
			// DoneSeen a finished pane read as unread here however often it
			// was looked at, and without Subagents a pane at rest lost its
			// waiting mark.
			s.Panes = append(s.Panes, navPane{
				ID:         w.ID,
				Name:       w.Title,
				Workspace:  w.Workspace,
				AgentState: w.AgentState,
				DoneSeen:   w.DoneSeen,
				Subagents:  w.Subagents,
			})
		}
		if len(s.Panes) > 0 {
			s.Count = len(s.Panes)
		}
		out = append(out, s)
	}
	if !seen {
		out = append([]navSession{current}, out...)
	}
	for _, h := range m.FederationHosts {
		if h.Name == m.attachedMachine() {
			continue
		}
		for _, fs := range h.Sessions {
			title := fs.Name
			if fs.DisplayName != "" {
				title = fs.DisplayName
			}
			s := navSession{Host: h.Name, Name: fs.Name, Title: title, Count: fs.WindowCount}
			if h.Status != string(federation.StatusUp) {
				s.Note = h.Name + " is not reachable"
			}
			out = append(out, s)
		}
	}
	return out
}

// navigatorRefreshCurrent rebuilds the attached session's entry in the open
// navigator from the windows this client holds now. A state sync calls it:
// the answer to a commander verb lands before the daemon's state does, so the
// tree rebuilt then still reads the old windows (DR-0002). The other sessions
// keep what the detail load read. Each panel keeps its cursor on its row.
func (m *OS) navigatorRefreshCurrent() {
	nav := &m.navigator
	if !nav.open {
		return
	}
	idx := -1
	for i := range nav.sessions {
		if nav.sessions[i].Current {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	rows := m.navigatorRows()
	keyAt := func(l *listnav.State) (string, bool) {
		if l.Cursor < 0 || l.Cursor >= len(rows) {
			return "", false
		}
		return m.navRowKey(rows[l.Cursor]), true
	}
	leftKey, leftOK := keyAt(&nav.list)
	rightKey, rightOK := keyAt(&nav.rightList)

	fresh := m.navigatorCurrentSession()
	fresh.Title = nav.sessions[idx].Title
	nav.sessions[idx] = fresh

	rows = m.navigatorRows()
	selectIn := func(l *listnav.State, key string) {
		for i, r := range rows {
			if m.navRowKey(r) == key {
				l.Cursor = i
				return
			}
		}
		l.Cursor = min(l.Cursor, max(len(rows)-1, 0))
	}
	if leftOK {
		selectIn(&nav.list, leftKey)
	}
	if rightOK {
		selectIn(&nav.rightList, rightKey)
	}
	m.MarkAllDirty()
}

// navigatorCurrentSession is the attached session from live state, with each
// pane's screen text read from this client's own copy of it.
func (m *OS) navigatorCurrentSession() navSession {
	name := m.SessionName
	if name == "" {
		name = "local"
	}
	s := navSession{Name: name, Title: name, Current: true, WorkspaceNames: map[int]string{}, Shell: m.navClientShell(), Bound: m.NumWorkspaces}
	maps.Copy(s.WorkspaceNames, m.WorkspaceNames)
	for i, w := range m.Windows {
		if w == nil || hiddenFromLists(w) {
			continue
		}
		cwd := w.Cwd
		if cwd == "" {
			cwd = w.DaemonCwd
		}
		state, seen := m.railAgentState(w.ID, w.AgentState, w.AgentCompletionSeq)
		s.Panes = append(s.Panes, navPane{
			ID:         w.ID,
			Name:       m.getWindowDisplayName(w),
			Title:      w.Title(),
			Command:    w.ForegroundCmd,
			Cwd:        cwd,
			Workspace:  w.Workspace,
			Focused:    i == m.FocusedWindow,
			AgentState: state,
			DoneSeen:   seen,
			Subagents:  w.AgentSubagents,
		})
		s.Panes[len(s.Panes)-1].setText(navScreenText(w, navTextLines))
	}
	if strip := m.scrollStripRanks(); len(strip) > 0 {
		stripRank := func(p navPane) int {
			if r, ok := strip[p.ID]; ok {
				return r
			}
			return len(strip)
		}
		sort.SliceStable(s.Panes, func(a, b int) bool {
			if s.Panes[a].Workspace != s.Panes[b].Workspace {
				return s.Panes[a].Workspace < s.Panes[b].Workspace
			}
			return stripRank(s.Panes[a]) < stripRank(s.Panes[b])
		})
	}
	s.Count = len(s.Panes)
	return s
}

// navClientShell is the base name of the shell this client asks a session
// it makes to run: the one the daemon runs in the attached session's panes
// unless that session was made by another client with another shell.
func (m *OS) navClientShell() string {
	preferred := ""
	if m.UserConfig != nil {
		preferred = m.UserConfig.Appearance.PreferredShell
	}
	shell, _ := config.ShellFor(preferred)
	return filepath.Base(shell)
}

// navScreenText is the last n non-blank-tailed lines of a pane's screen as
// plain text, read from the client's own copy.
func navScreenText(w *terminal.Window, n int) []string {
	if w == nil || w.Terminal == nil {
		return nil
	}
	w.RLockIO()
	defer w.RUnlockIO()
	width, height := w.Terminal.Width(), w.Terminal.Height()
	lines := make([]string, 0, height)
	var b strings.Builder
	for y := range height {
		b.Reset()
		for x := range width {
			c := w.Terminal.CellAt(x, y)
			switch {
			case c == nil:
				b.WriteByte(' ')
			case c.Content == "" && c.Width == 0:
				// The tail of a wide glyph.
			case c.Content == "":
				b.WriteByte(' ')
			default:
				b.WriteString(c.Content)
			}
		}
		lines = append(lines, strings.TrimRight(b.String(), " "))
	}
	return navLastLines(lines, n)
}

// navLastLines drops the blank lines at the end and keeps the last n.
func navLastLines(lines []string, n int) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// navigatorLoad reads what the tree does not hold yet, off the UI goroutine:
// for every session but the current one, its panes with their folders and
// commands, its workspace names, and each pane's last lines.
//
// Each machine is read in a goroutine of its own, so a slow machine costs its
// own rows and not the others'. All of them share one deadline, navLoadBudget,
// and a session not read by then is marked as not answering in time. Closing
// the navigator cancels the load. A call that fails leaves its connection out
// of step (see session.ErrVerbClientBroken), so the machine is dialled again
// for the next session, once.
func (m *OS) navigatorLoad() tea.Cmd {
	gen := m.navigator.gen
	build := m.DaemonClient.ClientVersion()
	attached := m.attachedMachine()
	byMachine := map[string][]navSession{}
	var order []string
	var jobs []navSession
	for _, s := range m.navigator.sessions {
		if s.Current || s.Note != "" {
			continue
		}
		machine := s.Host
		if machine == "" {
			machine = attached
		}
		if _, ok := byMachine[machine]; !ok {
			order = append(order, machine)
		}
		job := navSession{Host: s.Host, Name: s.Name}
		byMachine[machine] = append(byMachine[machine], job)
		jobs = append(jobs, job)
	}
	if len(jobs) == 0 {
		return func() tea.Msg { return NavigatorLoadedMsg{Gen: gen} }
	}
	ctx, cancel := context.WithTimeout(context.Background(), navLoadBudget)
	m.navigator.cancel = cancel
	hold := navHoldForTest()
	maxCaptures := navMaxCapturesInForce()
	ink := navThemeInk()
	return func() tea.Msg {
		defer cancel()
		hold(ctx)
		var (
			mu       sync.Mutex
			done     = map[string]navSession{}
			captures atomic.Int64
			wg       sync.WaitGroup
		)
		for _, machine := range order {
			wg.Add(1)
			go func(machine string, sessions []navSession) {
				defer wg.Done()
				dial := func() *session.VerbClient {
					var c *session.VerbClient
					var err error
					if machine == federation.LocalHostName {
						c, err = session.DialVerbClientAs(build)
					} else {
						c, _, err = session.DialVerbClientThroughHost(machine, build)
					}
					if err != nil {
						return nil
					}
					return c
				}
				c := dial()
				defer func() { _ = c.Close() }()
				parser := newNavParser(ink)
				defer parser.Close()
				for _, job := range sessions {
					if ctx.Err() != nil {
						return
					}
					if c == nil {
						mu.Lock()
						done[job.key()] = navSession{Host: job.Host, Name: job.Name, Note: "Could not reach this machine"}
						mu.Unlock()
						continue
					}
					s, ok, inStep := navLoadSession(ctx, c, job.Host, job.Name)
					if !inStep {
						_ = c.Close()
						c = dial()
					}
					if !ok {
						mu.Lock()
						done[job.key()] = navSession{Host: job.Host, Name: job.Name, Note: "Could not read this session"}
						mu.Unlock()
						continue
					}
					if c == nil {
						mu.Lock()
						done[job.key()] = s
						mu.Unlock()
						continue
					}
					for i := range s.Panes {
						if ctx.Err() != nil {
							break
						}
						if captures.Add(1) > int64(maxCaptures) {
							s.Panes[i].TextSkipped = true
							continue
						}
						text, styled, ok := navCapture(ctx, c, job.Name, s.Panes[i].ID, parser)
						if !ok {
							_ = c.Close()
							c = dial()
							if c == nil {
								break
							}
						}
						s.Panes[i].setText(text)
						s.Panes[i].Styled = styled
					}
					mu.Lock()
					done[job.key()] = s
					mu.Unlock()
				}
			}(machine, byMachine[machine])
		}
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-ctx.Done():
		}
		mu.Lock()
		defer mu.Unlock()
		out := make([]navSession, 0, len(jobs))
		for _, job := range jobs {
			if s, ok := done[job.key()]; ok {
				out = append(out, s)
				continue
			}
			out = append(out, navSession{Host: job.Host, Name: job.Name, Note: "Did not answer in time"})
		}
		return NavigatorLoadedMsg{Gen: gen, Sessions: out}
	}
}

// navCallTimeoutFor is navCallTimeout, cut to what is left of the load.
func navCallTimeoutFor(ctx context.Context) time.Duration {
	t := navCallTimeout
	if d, ok := ctx.Deadline(); ok {
		t = min(t, time.Until(d))
	}
	return max(t, time.Millisecond)
}

// navHoldForTest lets the end-to-end tests decide when a load reads.
//
// The hold_nav knob names a file. While it exists, a load that started while
// it existed waits before it reads anything, until the file goes or the
// load's deadline passes. A number in the file holds only that many loads, counted from
// the start of the process, so a test can hold one load and let the next run.
// Ordinary runs never set the knob.
func navHoldForTest() func(context.Context) {
	path := testknob.String("hold_nav")
	if path == "" {
		return func(context.Context) {}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return func(context.Context) {}
	}
	n := navHeldLoads.Add(1)
	if limit, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > int64(limit) {
		return func(context.Context) {}
	}
	return func(ctx context.Context) {
		for {
			if _, err := os.Stat(path); err != nil {
				return
			}
			// A load past its deadline goes on, to answer that it ran out
			// of time. A cancelled one still waits for the file, so a test
			// can hand its answer back after a newer load's.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// navHeldLoads counts the loads navHoldForTest has seen.
var navHeldLoads atomic.Int64

// navMaxCapturesInForce is navMaxCaptures, or the number the end-to-end
// tests set in the nav_captures knob to reach the cap with a few panes.
func navMaxCapturesInForce() int {
	if v, err := strconv.Atoi(testknob.String("nav_captures")); err == nil && v >= 0 {
		return v
	}
	return navMaxCaptures
}

// navLoadSession reads a session's panes and workspace names.
//
// ok is false when the panes could not be read. inStep is false when a call
// failed in a way that leaves the connection out of step, and the caller dials
// again before its next call.
func navLoadSession(ctx context.Context, c *session.VerbClient, host, name string) (s navSession, ok, inStep bool) {
	raw, err := c.CallWithTimeout("list-windows", map[string]any{"session": name}, navCallTimeoutFor(ctx))
	if err != nil {
		return navSession{}, false, navInStep(err)
	}
	var list struct {
		Focused string `json:"focused_window_id"`
		Shell   string `json:"shell"`
		Windows []struct {
			ID         string `json:"window_id"`
			Display    string `json:"display_name"`
			Title      string `json:"title"`
			Cwd        string `json:"cwd"`
			Command    string `json:"foreground_cmd"`
			Cmdline    string `json:"running_cmdline"`
			Workspace  int    `json:"workspace"`
			Scratch    bool   `json:"scratch"`
			AgentState string `json:"agent_state"`
		} `json:"windows"`
	}
	if jsonx.Unmarshal(raw, &list) != nil {
		return navSession{}, false, true
	}
	s = navSession{Host: host, Name: name, WorkspaceNames: map[int]string{}, Shell: list.Shell}
	for _, w := range list.Windows {
		if w.Scratch {
			continue
		}
		state := w.AgentState
		if state == "none" {
			state = ""
		}
		s.Panes = append(s.Panes, navPane{
			ID: w.ID, Name: w.Display, Title: w.Title, Cwd: w.Cwd, Command: w.Command, Cmdline: w.Cmdline,
			Workspace: w.Workspace, Focused: w.ID == list.Focused, AgentState: state,
		})
	}
	s.Count = len(s.Panes)
	raw, err = c.CallWithTimeout("session-info", map[string]any{"session": name}, navCallTimeoutFor(ctx))
	if err != nil {
		// The panes are worth more than the workspace names. They are kept.
		return s, true, navInStep(err)
	}
	{
		var info struct {
			Names map[string]string `json:"workspace_names"`
			Bound int               `json:"num_workspaces"`
		}
		if jsonx.Unmarshal(raw, &info) == nil {
			s.Bound = info.Bound
			for k, v := range info.Names {
				if n, err := strconv.Atoi(k); err == nil {
					s.WorkspaceNames[n] = v
				}
			}
		}
	}
	return s, true, true
}

// navInStep reports whether a failed call left its connection usable: the
// daemon answered with an error, so the reply was read.
func navInStep(err error) bool {
	_, answered := errors.AsType[*session.VerbCallError](err)
	return answered
}

// navCapture reads a pane's last lines with a styled capture-pane, and
// parses them (see navParser) into plain text and styled text. It
// reports false when the call failed in a way that leaves the connection out
// of step.
func navCapture(ctx context.Context, c *session.VerbClient, sessionName, window string, parser *navParser) (plain, styled []string, inStep bool) {
	raw, err := c.CallWithTimeout("capture-pane", map[string]any{
		"session": sessionName, "window": window, "source": "recent", "lines": navTextLines, "styled": true,
	}, navCallTimeoutFor(ctx))
	if err != nil {
		return nil, nil, navInStep(err)
	}
	var res struct {
		Content string `json:"content"`
	}
	if jsonx.Unmarshal(raw, &res) != nil {
		return nil, nil, true
	}
	plain, styled = parser.parse(res.Content, navTextLines)
	return plain, styled, true
}

// ApplyNavigatorLoaded merges a detail load into the tree. The cursor stays
// on the row it was on.
func (m *OS) ApplyNavigatorLoaded(msg NavigatorLoadedMsg) {
	nav := &m.navigator
	if !nav.open || msg.Gen != nav.gen {
		return
	}
	nav.loading = false
	before, had := m.navigatorSelectedKey()
	for _, loaded := range msg.Sessions {
		for i := range nav.sessions {
			s := &nav.sessions[i]
			if s.key() != loaded.key() {
				continue
			}
			title, note := s.Title, loaded.Note
			if note != "" && len(s.Panes) > 0 {
				// Keep the cached rows, with the note that says they could
				// not be read fresh.
				s.Note = note
				break
			}
			if loaded.Host == "" {
				loaded.keepAgentMarks(s)
			}
			*s = loaded
			s.Title = title
			s.Note = note
			break
		}
	}
	if had {
		m.navigatorSelectKey(before)
	}
	m.MarkAllDirty()
}

// navRowKey names a row so the cursor can find it again after the tree
// changes under it.
func (m *OS) navRowKey(r navRow) string {
	s := &m.navigator.sessions[r.Session]
	switch r.Kind {
	case navRowWorkspace:
		return s.key() + "\x00ws" + strconv.Itoa(r.Workspace)
	case navRowPane:
		return s.key() + "\x00pane" + s.Panes[r.Pane].ID
	}
	return s.key()
}

// navigatorSelectedKey is the key of the row under the cursor.
func (m *OS) navigatorSelectedKey() (string, bool) {
	rows := m.navigatorRows()
	l := m.navActiveList()
	if l.Cursor < 0 || l.Cursor >= len(rows) {
		return "", false
	}
	return m.navRowKey(rows[l.Cursor]), true
}

// navigatorHasKey reports whether a row with key is listed.
func (m *OS) navigatorHasKey(key string) bool {
	for _, r := range m.navigatorRows() {
		if m.navRowKey(r) == key {
			return true
		}
	}
	return false
}

// navigatorSelectKey puts the cursor on the row with key, when it is listed.
func (m *OS) navigatorSelectKey(key string) {
	for i, r := range m.navigatorRows() {
		if m.navRowKey(r) == key {
			m.navActiveList().Cursor = i
			return
		}
	}
}

// navExpanded reports whether a session or a workspace row is open.
func (m *OS) navExpanded(key string, def bool) bool {
	if v, ok := m.navigator.expanded[key]; ok {
		return v
	}
	return def
}

// navSessionDefaultExpanded reports whether a session row should be expanded by default.
func (m *OS) navSessionDefaultExpanded(current bool) bool {
	if m.navCommander() {
		if m.UserConfig != nil && m.UserConfig.Panes.CommanderExpandAll != nil {
			return *m.UserConfig.Panes.CommanderExpandAll || current
		}
		return true // Default to true in commander mode
	}
	if m.UserConfig != nil && m.UserConfig.Panes.NavigatorExpandAll {
		return true
	}
	return current
}

// navigatorRows is the list as it is drawn: the tree, or with a search the
// panes that match, best first.
func (m *OS) navigatorRows() []navRow {
	if m.navSearch() {
		return m.navigatorSearchRows()
	}
	var rows []navRow
	if m.navFlat() {
		// Every pane, in the tree's order. A session whose panes are not
		// known yet stands for them.
		for si := range m.navigator.sessions {
			s := &m.navigator.sessions[si]
			if len(s.Panes) == 0 {
				rows = append(rows, navRow{Kind: navRowSession, Session: si})
				continue
			}
			for _, ws := range s.workspaces() {
				for pi, p := range s.Panes {
					if p.Workspace == ws {
						rows = append(rows, navRow{Kind: navRowPane, Session: si, Workspace: ws, Pane: pi})
					}
				}
			}
		}
		return rows
	}
	for si := range m.navigator.sessions {
		s := &m.navigator.sessions[si]
		rows = append(rows, navRow{Kind: navRowSession, Session: si})
		if !m.navExpanded(s.key(), m.navSessionDefaultExpanded(s.Current)) {
			continue
		}
		for _, ws := range s.workspaces() {
			rows = append(rows, navRow{Kind: navRowWorkspace, Session: si, Workspace: ws})
			if !m.navExpanded(s.key()+"\x00ws"+strconv.Itoa(ws), true) {
				continue
			}
			for pi, p := range s.Panes {
				if p.Workspace == ws {
					rows = append(rows, navRow{Kind: navRowPane, Session: si, Workspace: ws, Pane: pi})
				}
			}
		}
	}
	return rows
}

// navigatorSearchRows is every pane that matches the query, best first. A
// pane's name, title, command, folder, session and workspace are matched
// fuzzily. Its screen text is matched as typed, ignoring case: a fuzzy match
// over a screen of text finds nearly anything. A session whose panes are not
// known is listed when its name matches.
//
// Both kinds of hit are ranked by the same fuzzy score, and a field hit wins
// a tie. A text hit scores its best whole occurrence of the query as one
// unbroken run (fuzzy.Matcher.FindRun). A field hit used to outrank every text hit, and that let a pane whose
// fields spell the query out of order, across a random id and a temp folder,
// take the cursor from the pane that shows the query whole: the joined fields
// are long enough to hold most short queries scattered.
func (m *OS) navigatorSearchRows() []navRow {
	q := strings.TrimSpace(m.navigator.list.Query.String())
	lq := strings.ToLower(q)
	type scored struct {
		row   navRow
		score int
	}
	var hits []scored
	var mt fuzzy.Matcher
	for si := range m.navigator.sessions {
		s := &m.navigator.sessions[si]
		if len(s.Panes) == 0 {
			if r, ok := mt.Find(q, s.Title+" "+s.Name+" "+s.Host); ok {
				hits = append(hits, scored{navRow{Kind: navRowSession, Session: si}, 2*r.Score + 1})
			}
			continue
		}
		for pi, p := range s.Panes {
			fields := strings.Join([]string{p.Name, p.Title, p.Command, p.Cwd, s.Title, s.Host, s.WorkspaceNames[p.Workspace]}, " ")
			row := navRow{Kind: navRowPane, Session: si, Workspace: p.Workspace, Pane: pi}
			// Scores are doubled so the field hit's tie break of one point
			// cannot pass a text hit that scored one point more.
			best, found := 0, false
			if r, ok := mt.Find(q, fields); ok {
				best, found = 2*r.Score+1, true
			}
			for i, line := range slices.Backward(p.lower) {
				if !strings.Contains(line, lq) {
					continue
				}
				// Each whole occurrence is scored as the run it is.
				// Find would score the first spread of the query's
				// characters in the line, which can come before the
				// occurrence and score far less. Lower case on both sides
				// keeps smart case out of a match that was made ignoring
				// case. A line the matcher still refuses scores nothing
				// and is kept.
				score := 0

				for at := 0; at <= len(line)-len(lq); {
					k := strings.Index(line[at:], lq)
					if k < 0 {
						break
					}
					if r, ok := mt.FindRun(lq, line, at+k); ok {
						score = max(score, 2*r.Score)
					}
					_, size := utf8.DecodeRuneInString(line[at+k:])
					at += k + max(size, 1)
				}
				if !found || score > best {
					best, found = score, true
					row.Snippet = strings.TrimSpace(p.Text[i])
				}
				break
			}
			if found {
				hits = append(hits, scored{row, best})
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return b.score - a.score })
	rows := make([]navRow, len(hits))
	for i, h := range hits {
		rows[i] = h.row
	}
	return rows
}

// navSearch reports whether a search is in force: a query with more than
// spaces in it. Every reader of the query asks this, so the list, the folds
// and the glyphs agree on whether the tree or the results are showing.
func (m *OS) navSearch() bool { return strings.TrimSpace(m.navigator.list.Query.String()) != "" }

// NavigatorRowCount is how many rows the list has.
func (m *OS) NavigatorRowCount() int { return len(m.navigatorRows()) }

// NavigatorMove moves the cursor by delta rows.
func (m *OS) NavigatorMove(delta int) {
	n := m.NavigatorRowCount()
	if n == 0 {
		return
	}
	if m.navigator.cmdPrompt == "" && m.navigator.cmdNotice != "" {
		m.navigator.cmdNotice = ""
	}
	l := m.navActiveList()
	l.Move(delta, n, m.navigatorVisibleRows(), m.listWraps(), nil)
	m.MarkAllDirty()
}

// NavigatorSelect puts the cursor on row i.
func (m *OS) NavigatorSelect(i int) {
	if i >= 0 && i < m.NavigatorRowCount() {
		if m.navigator.cmdPrompt == "" && m.navigator.cmdNotice != "" {
			m.navigator.cmdNotice = ""
		}
		m.navActiveList().Cursor = i
		m.MarkAllDirty()
	}
}

// NavigatorFold opens (open true) or shuts the session or workspace row
// under the cursor. On a pane row, shutting goes to its workspace row, and on
// a shut row or a pane it does nothing more. It does nothing in a search.
func (m *OS) NavigatorFold(open bool) {
	if m.navFlat() {
		return
	}
	rows := m.navigatorRows()
	l := m.navActiveList()
	if l.Cursor < 0 || l.Cursor >= len(rows) {
		return
	}
	r := rows[l.Cursor]
	s := &m.navigator.sessions[r.Session]
	key := m.navRowKey(r)
	switch r.Kind {
	case navRowPane:
		if !open {
			m.navigatorSelectKey(s.key() + "\x00ws" + strconv.Itoa(r.Workspace))
		}
	case navRowWorkspace:
		if !open && !m.navExpanded(key, true) {
			m.navigatorSelectKey(s.key())
			break
		}
		m.navigator.expanded[key] = open
	case navRowSession:
		m.navigator.expanded[key] = open
	}
	m.MarkAllDirty()
}

// NavigatorToggle opens a shut row and shuts an open one.
func (m *OS) NavigatorToggle() {
	rows := m.navigatorRows()
	l := m.navActiveList()
	if m.navFlat() || l.Cursor < 0 || l.Cursor >= len(rows) {
		return
	}
	r := rows[l.Cursor]
	if r.Kind == navRowPane {
		return
	}
	def := r.Kind == navRowWorkspace || m.navSessionDefaultExpanded(m.navigator.sessions[r.Session].Current)
	key := m.navRowKey(r)
	m.navigator.expanded[key] = !m.navExpanded(key, def)
	m.MarkAllDirty()
}

// NavigatorSearch moves the keyboard to the search line, or back to the list.
func (m *OS) NavigatorSearch(on bool) {
	m.navigator.searching = on
	m.MarkAllDirty()
}

// NavigatorSetQuery changes the search. The cursor goes to the best match.
func (m *OS) NavigatorSetQuery(q string) {
	m.navigator.list.Query.Set(q)
	m.navigatorRefiltered()
}

// NavigatorType edits the search line with a key, the way every filter line
// takes one: the caret moves, word keys delete a word, ctrl+u clears. It
// reports whether the key was the line's.
func (m *OS) NavigatorType(key, text string) bool {
	changed, consumed := m.navigator.list.Query.Edit(key, text, textedit.LineOpts{AllowClear: true})
	if changed {
		m.navigatorRefiltered()
	} else if consumed {
		m.MarkAllDirty()
	}
	return consumed
}

// NavigatorPaste types s into the search line at its caret.
func (m *OS) NavigatorPaste(s string) {
	if m.navigator.list.Query.Insert(s) {
		m.navigatorRefiltered()
	}
}

// navigatorRefiltered puts the cursor on the best match after the search
// changed, or on the current pane when there is no search.
func (m *OS) navigatorRefiltered() {
	m.navigator.list.Cursor, m.navigator.list.Scroll = 0, 0
	if !m.navSearch() {
		m.navigatorCursorToCurrent()
	}
	m.MarkAllDirty()
}

// NavigatorActivate goes to row i: a session row switches to the session, a
// workspace row to the workspace in it, and a pane row to the pane. The
// navigator closes first.
func (m *OS) NavigatorActivate(i int) {
	rows := m.navigatorRows()
	if i < 0 || i >= len(rows) {
		return
	}
	r := rows[i]
	s := m.navigator.sessions[r.Session]
	var paneID string
	var workspace int
	switch r.Kind {
	case navRowPane:
		paneID = s.Panes[r.Pane].ID
	case navRowWorkspace:
		workspace = r.Workspace
	}
	m.CloseNavigator()
	m.sidebarLeaveForJump()
	if !s.Current {
		if s.Host != "" && s.Host != m.attachedMachine() {
			// Off the Update goroutine and in every link state, as the rail
			// opens it. The workspace or pane the row names is focused when
			// the switch lands. See host_open.go.
			m.openRemoteSessionAt(s.Host, s.Name, workspace, paneID)
			return
		}
		if !m.openSession(s.Host, s.Name) {
			return
		}
	}
	m.focusSwitchTarget(workspace, paneID)
}

// NavigatorClickFolds folds the session or workspace row i on a click, and
// reports whether it did. A pane row is not folded: a click goes to it.
func (m *OS) NavigatorClickFolds(i int) bool {
	rows := m.navigatorRows()
	if m.navFlat() || i < 0 || i >= len(rows) || rows[i].Kind == navRowPane {
		return false
	}
	m.navigator.list.Cursor = i
	m.NavigatorToggle()
	return true
}

// NavigatorActivateSelected goes to the row under the cursor in the active panel.
func (m *OS) NavigatorActivateSelected() { m.NavigatorActivate(m.navActiveList().Cursor) }

// NavigatorMovePreview computes a human-readable preview of the move action
// between the active panel's item and the other panel's item, and reports whether the move is valid.
func (m *OS) NavigatorMovePreview() (preview string, valid bool) {
	if !m.navCommander() {
		return "", false
	}
	rows := m.navigatorRows()
	activeL := m.navActiveList()
	otherL := m.navOtherList()
	if activeL.Cursor < 0 || activeL.Cursor >= len(rows) || otherL.Cursor < 0 || otherL.Cursor >= len(rows) {
		return "", false
	}
	srcRow := rows[activeL.Cursor]
	dstRow := rows[otherL.Cursor]

	if srcRow.Session < 0 || srcRow.Session >= len(m.navigator.sessions) ||
		dstRow.Session < 0 || dstRow.Session >= len(m.navigator.sessions) {
		return "", false
	}

	srcSess := m.navigator.sessions[srcRow.Session]
	dstSess := m.navigator.sessions[dstRow.Session]

	if srcRow.Kind == navRowSession {
		return "Cannot move a whole session", false
	}

	if srcSess.Host != dstSess.Host {
		return "Cross-machine moves not supported", false
	}

	if srcRow.Kind == navRowPane {
		if srcRow.Pane < 0 || srcRow.Pane >= len(srcSess.Panes) {
			return "", false
		}
		srcPane := srcSess.Panes[srcRow.Pane]
		switch dstRow.Kind {
		case navRowPane:
			if dstRow.Pane < 0 || dstRow.Pane >= len(dstSess.Panes) {
				return "", false
			}
			dstPane := dstSess.Panes[dstRow.Pane]
			if srcPane.ID == dstPane.ID {
				return fmt.Sprintf("Pane '%s' is already selected", srcPane.label()), false
			}
			if srcSess.Name == dstSess.Name && srcPane.Workspace == dstPane.Workspace {
				return fmt.Sprintf("Move '%s' underneath '%s'", srcPane.label(), dstPane.label()), true
			}
			return fmt.Sprintf("Move '%s' under '%s' (%s · w%d)", srcPane.label(), dstPane.label(), dstSess.Name, m.workspaceDisplayNumber(dstPane.Workspace)), true

		case navRowWorkspace:
			dstWs := dstRow.Workspace
			dispDstWs := m.workspaceDisplayNumber(dstWs)
			if srcSess.Name == dstSess.Name && srcPane.Workspace == dstWs {
				return fmt.Sprintf("Pane '%s' is already in workspace %d", srcPane.label(), dispDstWs), false
			}
			return fmt.Sprintf("Move '%s' into %s (w%d)", srcPane.label(), dstSess.Name, dispDstWs), true

		case navRowSession:
			if srcSess.Name == dstSess.Name {
				return fmt.Sprintf("Pane '%s' is already in session '%s'", srcPane.label(), dstSess.Name), false
			}
			dstWs := 1
			if len(dstSess.Panes) > 0 {
				dstWs = dstSess.Panes[0].Workspace
			}
			return fmt.Sprintf("Move '%s' into session '%s' (w%d)", srcPane.label(), dstSess.Name, m.workspaceDisplayNumber(dstWs)), true
		}
	}

	if srcRow.Kind == navRowWorkspace {
		srcWs := srcRow.Workspace
		dispSrcWs := m.workspaceDisplayNumber(srcWs)
		n := 0
		for _, p := range srcSess.Panes {
			if p.Workspace == srcWs {
				n++
			}
		}
		if n == 0 {
			return fmt.Sprintf("Workspace %d has no panes to move", dispSrcWs), false
		}

		switch dstRow.Kind {
		case navRowWorkspace:
			dstWs := dstRow.Workspace
			dispDstWs := m.workspaceDisplayNumber(dstWs)
			if srcSess.Name == dstSess.Name {
				if srcWs == dstWs {
					return fmt.Sprintf("Workspace %d is already here", dispSrcWs), false
				}
				return fmt.Sprintf("Reorder workspace %d underneath workspace %d", dispSrcWs, dispDstWs), true
			}
			return fmt.Sprintf("Move workspace %d (%d panes) into %s (w%d)", dispSrcWs, n, dstSess.Name, dispDstWs), true

		case navRowPane:
			if dstRow.Pane < 0 || dstRow.Pane >= len(dstSess.Panes) {
				return "", false
			}
			dstPane := dstSess.Panes[dstRow.Pane]
			if srcSess.Name == dstSess.Name && srcWs == dstPane.Workspace {
				return fmt.Sprintf("Panes already in workspace %d", dispSrcWs), false
			}
			return fmt.Sprintf("Move workspace %d (%d panes) into %s (w%d)", dispSrcWs, n, dstSess.Name, m.workspaceDisplayNumber(dstPane.Workspace)), true

		case navRowSession:
			if srcSess.Name == dstSess.Name {
				return fmt.Sprintf("Workspace %d is already in session '%s'", dispSrcWs, srcSess.Name), false
			}
			// It arrives as a workspace of its own, so it needs a free
			// number there (DR-0004).
			bound := m.navBound(&dstSess)
			ws, ok := dstSess.freeWorkspace(bound)
			if !ok {
				return fmt.Sprintf("Session '%s' is full (%d/%d workspaces)", dstSess.Name, len(dstSess.workspaces()), bound), false
			}
			return fmt.Sprintf("Move workspace %d (%d panes) into session '%s' as w%d", dispSrcWs, n, dstSess.Name, m.workspaceDisplayNumber(ws)), true
		}
	}

	return "", false
}

// navMoveTarget is the workspace of the destination session that a move of
// src onto dst lands in. A workspace dropped on another session's header
// takes that session's first free number, and ok is false when it has none.
// The preview, the ghost and the move all read it (DR-0004).
func (m *OS) navMoveTarget(src, dst navRow) (ws int, ok bool) {
	dstSess := &m.navigator.sessions[dst.Session]
	switch dst.Kind {
	case navRowPane:
		return dstSess.Panes[dst.Pane].Workspace, true
	case navRowWorkspace:
		return dst.Workspace, true
	}
	if src.Kind == navRowWorkspace && src.Session != dst.Session {
		return dstSess.freeWorkspace(m.navBound(dstSess))
	}
	if len(dstSess.Panes) > 0 {
		return dstSess.Panes[0].Workspace, true
	}
	return 1, true
}

// navReorderOrder is the session's workspaces with src moved to just after
// dst, the order set-workspace-order is sent.
func navReorderOrder(existing []int, src, dst int) []int {
	var order []int
	for _, ws := range existing {
		if ws == src {
			continue
		}
		order = append(order, ws)
		if ws == dst {
			order = append(order, src)
		}
	}
	if !slices.Contains(order, src) {
		order = append(order, src)
	}
	return order
}

// navGhost is the line the inactive commander panel draws where a move
// lands (DR-0004). It is drawn, not listed: the rows and cursors stay as
// they are.
type navGhost struct {
	// After is the row the ghost line follows.
	After int
	// Dim is the source row, drawn as leaving, or -1.
	Dim  int
	Text string
	// Blocked says the move cannot land: the ghost is the reason, drawn in
	// the warning ink.
	Blocked bool
}

// navLastRow is the index of the last row of session si, or of its
// workspace ws when ws is not 0, and -1 when none is listed.
func navLastRow(rows []navRow, si, ws int) int {
	last := -1
	for i, r := range rows {
		if r.Session == si && (ws == 0 || (r.Kind != navRowSession && r.Workspace == ws)) {
			last = i
		}
	}
	return last
}

// navMoveGhost is the ghost of the move under the two cursors, and false
// when there is none to draw: not in commander, a search in force, or a move
// that would do nothing.
func (m *OS) navMoveGhost() (navGhost, bool) {
	if !m.navCommander() || m.navSearch() {
		return navGhost{}, false
	}
	rows := m.navigatorRows()
	a, o := m.navActiveList().Cursor, m.navOtherList().Cursor
	if a < 0 || a >= len(rows) || o < 0 || o >= len(rows) {
		return navGhost{}, false
	}
	src, dst := rows[a], rows[o]
	srcSess, dstSess := &m.navigator.sessions[src.Session], &m.navigator.sessions[dst.Session]
	_, valid := m.NavigatorMovePreview()
	disp := m.workspaceDisplayNumber
	g := navGhost{Dim: a}

	if src.Kind == navRowWorkspace && dst.Kind == navRowSession && src.Session != dst.Session && srcSess.Host == dstSess.Host {
		g.After = navLastRow(rows, dst.Session, 0)
		bound := m.navBound(dstSess)
		ws, ok := dstSess.freeWorkspace(bound)
		if !ok {
			// Right under the header the target cursor is on, where it is
			// read, not at the session's end, which is often off the panel.
			g.After, g.Dim, g.Blocked = o, -1, true
			g.Text = fmt.Sprintf("✕ full (%d/%d workspaces)", len(dstSess.workspaces()), bound)
			return g, true
		}
		if !valid {
			return navGhost{}, false
		}
		g.Text = fmt.Sprintf("+ workspace %d (%s, from w%d)", disp(ws), plural.Count(srcSess.paneCount(src.Workspace), "pane"), disp(src.Workspace))
		return g, true
	}
	if !valid {
		return navGhost{}, false
	}
	ws, _ := m.navMoveTarget(src, dst)
	g.After = navLastRow(rows, dst.Session, ws)
	switch src.Kind {
	case navRowPane:
		g.Text = "+ ↳ " + srcSess.Panes[src.Pane].label() + " (move)"
		if dst.Kind == navRowPane {
			g.After = o
		}
	case navRowWorkspace:
		if src.Session == dst.Session && dst.Kind == navRowWorkspace {
			existing := srcSess.workspaces()
			order := navReorderOrder(existing, src.Workspace, dst.Workspace)
			landing := existing[slices.Index(order, src.Workspace)]
			g.Text = fmt.Sprintf("↳ w%d -> w%d", disp(src.Workspace), disp(landing))
			if name := srcSess.WorkspaceNames[src.Workspace]; name != "" {
				g.Text += ": " + name
			}
		} else {
			g.Text = fmt.Sprintf("+ ↳ w%d (%s) (move)", disp(src.Workspace), plural.Count(srcSess.paneCount(src.Workspace), "pane"))
		}
	default:
		return navGhost{}, false
	}
	if g.After < 0 {
		g.After = navLastRow(rows, dst.Session, 0)
	}
	return g, true
}

// NavigatorMoveItem moves the selected pane or workspace from the active panel
// to the target location highlighted in the other panel.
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

	rows := m.navigatorRows()
	activeL := m.navActiveList()
	otherL := m.navOtherList()
	srcRow := rows[activeL.Cursor]
	dstRow := rows[otherL.Cursor]
	srcSess := m.navigator.sessions[srcRow.Session]
	dstSess := m.navigator.sessions[dstRow.Session]

	dstWorkspace, _ := m.navMoveTarget(srcRow, dstRow)

	fromSess := srcSess.Name
	toSess := dstSess.Name
	host := srcSess.Host
	build := ""
	if m.DaemonClient != nil {
		build = m.DaemonClient.ClientVersion()
	}

	if srcRow.Kind == navRowPane {
		srcPane := srcSess.Panes[srcRow.Pane]
		windowID := srcPane.ID
		m.navigator.cmdNotice = navMoveTense(preview, true)
		m.MarkAllDirty()

		isSiblingMove := (dstRow.Kind == navRowPane)
		var dstPaneID string
		if isSiblingMove {
			dstPaneID = dstSess.Panes[dstRow.Pane].ID
		}

		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()

			if fromSess == toSess && isSiblingMove {
				params := map[string]any{
					"session": fromSess,
					"window":  windowID,
					"beside":  dstPaneID,
					"side":    "down",
				}
				_, err = c.Call("move-window", params)
			} else {
				params := map[string]any{
					"session":   fromSess,
					"window":    windowID,
					"workspace": dstWorkspace,
				}
				if fromSess != toSess {
					params["to_session"] = toSess
				}
				_, err = c.Call("move-window", params)
				if err == nil && isSiblingMove {
					_, _ = c.Call("move-window", map[string]any{
						"session": toSess,
						"window":  windowID,
						"beside":  dstPaneID,
						"side":    "down",
					})
				}
			}
			notice := navMoveTense(preview, false)
			if err != nil {
				notice = fmt.Sprintf("Move failed: %v", err)
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	}

	if srcRow.Kind == navRowWorkspace {
		srcWs := srcRow.Workspace
		if fromSess == toSess && dstRow.Kind == navRowWorkspace {
			dstWs := dstRow.Workspace
			newOrder := navReorderOrder(srcSess.workspaces(), srcWs, dstWs)
			m.navigator.cmdNotice = navMoveTense(preview, true)
			m.MarkAllDirty()

			return func() tea.Msg {
				c, err := dialSessionDaemon(host, build)
				if err != nil {
					return NavigatorCmdDoneMsg{Err: err}
				}
				defer func() { _ = c.Close() }()
				_, err = c.Call("set-workspace-order", map[string]any{
					"session": fromSess,
					"order":   newOrder,
				})
				notice := navMoveTense(preview, false)
				if err != nil {
					notice = fmt.Sprintf("Reorder failed: %v", err)
				}
				return NavigatorCmdDoneMsg{Notice: notice, Err: err}
			}
		}

		var panesToMove []string
		for _, p := range srcSess.Panes {
			if p.Workspace == srcWs {
				panesToMove = append(panesToMove, p.ID)
			}
		}
		m.navigator.cmdNotice = navMoveTense(preview, true)
		m.MarkAllDirty()

		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			for _, pid := range panesToMove {
				params := map[string]any{
					"session":   fromSess,
					"window":    pid,
					"workspace": dstWorkspace,
				}
				if fromSess != toSess {
					params["to_session"] = toSess
				}
				if _, err := c.Call("move-window", params); err != nil {
					return NavigatorCmdDoneMsg{Notice: fmt.Sprintf("Move failed: %v", err), Err: err}
				}
			}
			return NavigatorCmdDoneMsg{Notice: navMoveTense(preview, false), Err: nil}
		}
	}
	return nil
}

// navCommanderConfirmClose reports whether Pane Commander asks before closing
// a session (or pane, honoring appearance.confirm_close). Defaults to true.
func (m *OS) navCommanderConfirmClose() bool {
	if m.UserConfig != nil && m.UserConfig.Panes.CommanderConfirmClose != nil {
		return *m.UserConfig.Panes.CommanderConfirmClose
	}
	return true
}

// navNeedsCloseConfirm reports whether closing r in sess should prompt first.
func (m *OS) navNeedsCloseConfirm(r navRow, sess navSession) bool {
	if !m.navCommanderConfirmClose() {
		return false
	}
	switch r.Kind {
	case navRowSession:
		return true
	case navRowPane:
		if r.Pane < 0 || r.Pane >= len(sess.Panes) {
			return false
		}
		switch m.Settings.ConfirmClose {
		case config.ConfirmCloseAlways:
			return true
		case config.ConfirmCloseBusy:
			p := sess.Panes[r.Pane]
			return p.AgentState != "" || p.Cmdline != ""
		}
	}
	return false
}

// NavigatorCloseItem closes/kills the selected pane or session in commander mode.
// When confirmation is enabled, it opens an inline prompt instead of closing immediately.
func (m *OS) NavigatorCloseItem() tea.Cmd {
	if !m.navCommander() {
		return nil
	}
	rows := m.navigatorRows()
	l := m.navActiveList()
	if l.Cursor < 0 || l.Cursor >= len(rows) {
		return nil
	}
	r := rows[l.Cursor]
	sess := m.navigator.sessions[r.Session]

	if r.Kind == navRowSession && sess.Current {
		m.navigator.cmdNotice = "Cannot close the attached session from Commander"
		m.MarkAllDirty()
		return nil
	}

	if m.navNeedsCloseConfirm(r, sess) {
		m.navigator.cmdPrompt = "close"
		switch r.Kind {
		case navRowSession:
			m.navigator.cmdNotice = fmt.Sprintf("Close session '%s' (%d panes)? [y] confirm  [n/esc] cancel", sess.Name, len(sess.Panes))
		case navRowPane:
			p := sess.Panes[r.Pane]
			m.navigator.cmdNotice = fmt.Sprintf("Close pane '%s'? [y] confirm  [n/esc] cancel", p.Title)
		}
		m.MarkAllDirty()
		return nil
	}

	return m.executeNavigatorClose(r, sess)
}

// NavigatorConfirmClose executes a pending close confirmation prompt.
func (m *OS) NavigatorConfirmClose() tea.Cmd {
	if !m.navCommander() || m.navigator.cmdPrompt != "close" {
		return nil
	}
	m.navigator.cmdPrompt = ""
	rows := m.navigatorRows()
	l := m.navActiveList()
	if l.Cursor < 0 || l.Cursor >= len(rows) {
		m.navigator.cmdNotice = ""
		m.MarkAllDirty()
		return nil
	}
	r := rows[l.Cursor]
	sess := m.navigator.sessions[r.Session]
	return m.executeNavigatorClose(r, sess)
}

func (m *OS) executeNavigatorClose(r navRow, sess navSession) tea.Cmd {
	host := sess.Host
	build := ""
	if m.DaemonClient != nil {
		build = m.DaemonClient.ClientVersion()
	}

	switch r.Kind {
	case navRowPane:
		if r.Pane < 0 || r.Pane >= len(sess.Panes) {
			return nil
		}
		p := sess.Panes[r.Pane]
		m.navigator.cmdNotice = fmt.Sprintf("Closing pane '%s'…", p.Title)
		m.MarkAllDirty()
		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			_, err = c.Call("close-window", map[string]any{
				"session": sess.Name,
				"window":  p.ID,
			})
			notice := fmt.Sprintf("Closed pane '%s'", p.Title)
			if err != nil {
				notice = fmt.Sprintf("Close failed: %v", err)
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	case navRowSession:
		if sess.Current {
			m.navigator.cmdNotice = "Cannot close the attached session from Commander"
			m.MarkAllDirty()
			return nil
		}
		m.navigator.cmdNotice = fmt.Sprintf("Closing session '%s'…", sess.Name)
		m.MarkAllDirty()
		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			_, err = c.Call("kill-session", map[string]any{
				"session": sess.Name,
			})
			notice := fmt.Sprintf("Closed session '%s'", sess.Name)
			if err != nil {
				notice = fmt.Sprintf("Close failed: %v", err)
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	}
	return nil
}

// NavigatorNewItem creates a new session ("s"), workspace ("w"), or pane ("p").
func (m *OS) NavigatorNewItem(kind string) tea.Cmd {
	rows := m.navigatorRows()
	l := m.navActiveList()
	var sess navSession
	ws := 1
	if l.Cursor >= 0 && l.Cursor < len(rows) {
		r := rows[l.Cursor]
		sess = m.navigator.sessions[r.Session]
		switch r.Kind {
		case navRowWorkspace:
			ws = r.Workspace
		case navRowPane:
			ws = sess.Panes[r.Pane].Workspace
		case navRowSession:
			if len(sess.Panes) > 0 {
				ws = sess.Panes[0].Workspace
			} else {
				ws = 1
			}
		}
	} else if len(m.navigator.sessions) > 0 {
		sess = m.navigator.sessions[0]
	}

	host := sess.Host
	build := ""
	if m.DaemonClient != nil {
		build = m.DaemonClient.ClientVersion()
	}

	m.navigator.cmdPrompt = ""

	switch kind {
	case "s":
		m.navigator.cmdNotice = "Creating new session…"
		m.MarkAllDirty()
		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			raw, err := c.Call("new-session", map[string]any{})
			notice := "Created new session"
			if err != nil {
				notice = fmt.Sprintf("Failed to create session: %v", err)
			} else {
				var res struct {
					Name string `json:"name"`
				}
				_ = jsonx.Unmarshal(raw, &res)
				if res.Name != "" {
					notice = fmt.Sprintf("Created session '%s'", res.Name)
				}
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	case "w":
		maxWs := 0
		for _, p := range sess.Panes {
			if p.Workspace > maxWs {
				maxWs = p.Workspace
			}
		}
		for ws := range sess.WorkspaceNames {
			if ws > maxWs {
				maxWs = ws
			}
		}
		newWs := maxWs + 1
		dispNewWs := m.workspaceDisplayNumber(newWs)
		m.navigator.cmdNotice = fmt.Sprintf("Creating workspace %d in '%s'…", dispNewWs, sess.Name)
		m.MarkAllDirty()
		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			_, err = c.Call("new-window", map[string]any{
				"session":   sess.Name,
				"workspace": newWs,
			})
			notice := fmt.Sprintf("Created workspace %d in '%s'", dispNewWs, sess.Name)
			if err != nil {
				notice = fmt.Sprintf("Failed to create workspace: %v", err)
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	case "p":
		dispWs := m.workspaceDisplayNumber(ws)
		m.navigator.cmdNotice = fmt.Sprintf("Creating pane in '%s' (w%d)…", sess.Name, dispWs)
		m.MarkAllDirty()
		return func() tea.Msg {
			c, err := dialSessionDaemon(host, build)
			if err != nil {
				return NavigatorCmdDoneMsg{Err: err}
			}
			defer func() { _ = c.Close() }()
			_, err = c.Call("new-window", map[string]any{
				"session":   sess.Name,
				"workspace": ws,
			})
			notice := fmt.Sprintf("Created pane in '%s' (w%d)", sess.Name, dispWs)
			if err != nil {
				notice = fmt.Sprintf("Failed to create pane: %v", err)
			}
			return NavigatorCmdDoneMsg{Notice: notice, Err: err}
		}
	}
	return nil
}
