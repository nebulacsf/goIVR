package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// newTestPicker pushes a file picker that already has one chosen path, so the
// apply row has something to hand back and the assertions do not depend on the
// contents of the directory the test runs in.
func newTestPicker(t *testing.T, picked ...string) (*Model, *filePickPanel, *string) {
	t.Helper()
	m := testModel(t, &fakeBridge{})
	var got string
	var calls int
	p := newFilePickPanel("file", len(picked) > 1, func(mm *Model, value string) tea.Cmd {
		calls++
		got = value
		return nil
	})
	p.picked = append([]string{}, picked...)
	m.push(p)
	if calls != 0 {
		t.Fatalf("the picker applied %d times before any key was pressed", calls)
	}
	return m, p, &got
}

// The apply row is the second stop of the picker's focus: tab reaches it, and
// enter there applies the selection. It is the route that works in a terminal
// which swallows ctrl+s, so no control key is involved anywhere in the sequence.
func TestPickerAppliesWithTabThenEnter(t *testing.T) {
	m, p, got := newTestPicker(t, "/tmp/leads.csv")

	if p.onApply {
		t.Fatal("the picker opened focused on the apply row")
	}
	press(m, "tab")
	if !p.onApply {
		t.Fatal("tab from the list did not move the focus to the apply row")
	}
	press(m, "enter")
	if *got != "/tmp/leads.csv" {
		t.Fatalf("enter on the apply row handed back %q, want the chosen path", *got)
	}
	if _, still := m.top().(*formPanel); still {
		t.Fatal("applying the picker did not close it")
	}
}

// Space confirms the apply row as well, so operators need not remember which of
// the two keys confirms in each kind of row.
func TestPickerAppliesWithSpaceOnTheApplyRow(t *testing.T) {
	m, p, got := newTestPicker(t, "/tmp/a.csv", "/tmp/b.csv")
	press(m, "tab")
	if !p.onApply {
		t.Fatal("tab did not reach the apply row")
	}
	press(m, " ")
	if *got != "/tmp/a.csv,/tmp/b.csv" {
		t.Fatalf("space on the apply row handed back %q, want both chosen paths", *got)
	}
}

// shift+tab toggles the two-stop cycle in the other direction: it is the same
// pair of positions, so the operator can never get stuck off the list.
func TestPickerShiftTabTogglesTheApplyRow(t *testing.T) {
	m, p, _ := newTestPicker(t, "/tmp/leads.csv")
	press(m, "shift+tab")
	if !p.onApply {
		t.Fatal("shift+tab did not reach the apply row")
	}
	press(m, "shift+tab")
	if p.onApply {
		t.Fatal("a second shift+tab did not return to the list")
	}
}

// ctrl+s keeps working as an alias from either stop, for the terminals where it
// does reach the program.
func TestPickerKeepsCtrlSAsAnAlias(t *testing.T) {
	for _, onApply := range []bool{false, true} {
		m, _, got := newTestPicker(t, "/tmp/leads.csv")
		if onApply {
			press(m, "tab")
		}
		press(m, "ctrl+s")
		if *got != "/tmp/leads.csv" {
			t.Fatalf("ctrl+s with onApply=%v handed back %q, want the chosen path", onApply, *got)
		}
	}
}

// Keys pressed on the apply row must not reach the filepicker: a stray space or
// a letter there cannot move the selection the operator is about to confirm.
func TestPickerApplyRowDoesNotMoveTheSelection(t *testing.T) {
	m, p, got := newTestPicker(t, "/tmp/leads.csv")
	press(m, "tab")
	before := p.picked
	for _, k := range []string{"x", "j", "k", "l", "h"} {
		press(m, k)
	}
	if len(p.picked) != len(before) || strings.Join(p.picked, ",") != strings.Join(before, ",") {
		t.Fatalf("keys on the apply row changed the selection to %v", p.picked)
	}
	if *got != "" {
		t.Fatalf("a stray key applied the picker with %q", *got)
	}
}

// esc cancels the picker from either stop and never hands anything back: the
// field that asked for the file must keep whatever it already had.
func TestPickerEscCancelsFromEitherStop(t *testing.T) {
	for _, onApply := range []bool{false, true} {
		m, p, got := newTestPicker(t, "/tmp/leads.csv")
		if onApply {
			press(m, "tab")
		}
		press(m, "esc")
		if *got != "" {
			t.Fatalf("esc with onApply=%v handed back %q, want nothing", onApply, *got)
		}
		if m.top() == panel(p) {
			t.Fatalf("esc with onApply=%v left the picker on the stack", onApply)
		}
	}
}

// The view names the apply row and the route to it, so the footer never promises
// ctrl+s as the only way to confirm.
func TestPickerViewShowsTheApplyRow(t *testing.T) {
	m, p, _ := newTestPicker(t, "/tmp/leads.csv")
	view := p.view(m)
	if !strings.Contains(view, "▶ apply") {
		t.Errorf("picker view does not show the apply row:\n%s", view)
	}
	if strings.Contains(view, "ctrl+s apply") {
		t.Errorf("picker view still presents ctrl+s as the only way to apply:\n%s", view)
	}
	press(m, "tab")
	if view := p.view(m); !strings.Contains(view, "enter apply") {
		t.Errorf("a focused apply row does not name enter:\n%s", view)
	}
}
