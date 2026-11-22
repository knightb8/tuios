package app

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// previewOS is a commander with two panes in one workspace, the first renamed.
func previewOS(t *testing.T) *OS {
	t.Helper()
	m := newNarrowOS(t, 120, 40)
	m.OpenNavigator()
	t.Cleanup(m.CloseNavigator)
	m.navigator.sessions = []navSession{{
		Name:    "s1",
		Current: true,
		Panes: []navPane{
			{ID: "p1", Name: "build", Title: "zsh", Workspace: 1},
			{ID: "p2", Title: "logs", Workspace: 1},
		},
	}}
	m.NavigatorToggleCommander()
	// Rows: 0 session, 1 workspace, 2 p1, 3 p2.
	m.NavigatorSelect(2)
	m.navigator.rightList.Cursor = 3
	return m
}

// TestNavigatorPreviewUsesDisplayName is DR-0003 part 1.
func TestNavigatorPreviewUsesDisplayName(t *testing.T) {
	m := previewOS(t)
	prev, valid := m.NavigatorMovePreview()
	if !valid {
		t.Fatalf("expected a valid move, got %q", prev)
	}
	if !strings.Contains(prev, "'build'") || strings.Contains(prev, "zsh") {
		t.Errorf("preview %q should name p1 by its name 'build', not its title", prev)
	}
	if !strings.Contains(prev, "'logs'") {
		t.Errorf("preview %q should name p2 by its title when it has no name", prev)
	}
}

// TestNavigatorPreviewReadsApartFromNotice is DR-0003 part 2.
func TestNavigatorPreviewReadsApartFromNotice(t *testing.T) {
	m := previewOS(t)
	pal := m.overlayUI()
	line := ansi.Strip(m.navigatorSearchLine(100, pal.Surface, pal))
	if !strings.Contains(line, "[m] Move 'build'") {
		t.Errorf("preview line %q should start with the key that does it", line)
	}

	m.NavigatorMoveItem()
	line = ansi.Strip(m.navigatorSearchLine(100, pal.Surface, pal))
	if !strings.Contains(line, "Moving 'build'") || strings.Contains(line, "[m]") {
		t.Errorf("in-flight line %q should read Moving, with no key hint", line)
	}

	prev, _ := m.NavigatorMovePreview()
	m.Update(NavigatorCmdDoneMsg{Notice: navMoveTense(prev, false)})
	line = ansi.Strip(m.navigatorSearchLine(100, pal.Surface, pal))
	if !strings.Contains(line, "Moved 'build'") || strings.Contains(line, "[m]") {
		t.Errorf("done line %q should read Moved, with no key hint", line)
	}
}
