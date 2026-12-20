package tui

import (
	"os"
	"strings"

	"github.com/charmbracelet/bubbles/filepicker"
	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// filePickPanel is the file chooser behind `import --file` and `export --out`.
// It reuses bubbles/filepicker and only adds what the flags need: the ability
// to collect several paths (a repeatable --file) and a confirm key that hands
// the result back to the form field that asked for it. The apply row is the
// last stop of a two-position focus cycle (list, apply) so the selection can be
// confirmed with enter alone, without relying on ctrl+s.
type filePickPanel struct {
	field   string
	picker  filepicker.Model
	picked  []string
	onPick  func(m *Model, value string) tea.Cmd
	keys    screenKeys
	onApply bool
}

func newFilePickPanel(field string, collect bool, onPick func(m *Model, value string) tea.Cmd) *filePickPanel {
	p := &filePickPanel{field: field, picker: filepicker.New(), onPick: onPick}
	if wd, err := os.Getwd(); err == nil {
		p.picker.CurrentDirectory = wd
	}
	// Directories are navigable but not selectable: `--out` wants a path to
	// create and `--file` wants a CSV that exists, so a directory is never a
	// valid answer and must stay a place to walk into.
	p.picker.DirAllowed = false
	p.picker.FileAllowed = true
	p.picker.ShowHidden = false
	p.picker.AutoHeight = false
	p.picker.Height = 12
	// Backspace walks up a directory; esc must cancel the whole panel, so the
	// picker keeps "h"/"left" only.
	p.picker.KeyMap.Back = key.NewBinding(key.WithKeys("h", "left", "backspace"), key.WithHelp("h", "up a directory"))
	p.picker.KeyMap.Open = key.NewBinding(key.WithKeys("right", "l"), key.WithHelp("l", "open"))
	p.keys = hints(
		group(
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "choose")),
			key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "apply row")),
			key.NewBinding(key.WithKeys("ctrl+s"), key.WithHelp("ctrl+s", "alias")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		),
		group(
			key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "move")),
			key.NewBinding(key.WithKeys("h", "backspace"), key.WithHelp("h", "up a directory")),
			key.NewBinding(key.WithKeys("l", "right"), key.WithHelp("l", "enter a directory")),
		),
	)
	return p
}

func (p *filePickPanel) capturesKeys() bool { return true }

func (p *filePickPanel) title(*Model) string { return "pick a file for --" + p.field }

func (p *filePickPanel) init(*Model) tea.Cmd { return p.picker.Init() }

func (p *filePickPanel) refresh(*Model) tea.Cmd { return nil }

func (p *filePickPanel) help(*Model) screenKeys { return p.keys }

func (p *filePickPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		var cmd tea.Cmd
		p.picker, cmd = p.picker.Update(msg)
		return cmd
	}
	switch k.String() {
	case "esc":
		return m.pop()
	case "tab", "shift+tab":
		// Two focus stops only: the list and the apply row. tab and shift+tab both
		// toggle, which is the same thing in a cycle of two.
		p.onApply = !p.onApply
		return nil
	case "ctrl+s":
		return p.apply(m)
	}
	if p.onApply {
		// On the apply row the picker owns nothing: enter and space confirm, every
		// other printable key is swallowed so it cannot move the selection.
		if k.String() == "enter" || k.String() == " " {
			return p.apply(m)
		}
		return nil
	}
	switch k.String() {
	case "enter":
		// The picker reports a selection on its own Select key ("enter") and
		// only for a file it allows; a directory is walked into by the picker
		// itself, so this appends just real files. Pressing enter on a second
		// file appends again, which is how a repeatable --file takes more than
		// one CSV.
		var cmd tea.Cmd
		p.picker, cmd = p.picker.Update(msg)
		if did, path := p.picker.DidSelectFile(msg); did {
			p.picked = append(p.picked, path)
		}
		return cmd
	}
	var cmd tea.Cmd
	p.picker, cmd = p.picker.Update(msg)
	return cmd
}

// apply closes the picker and hands the chosen paths back to the field that
// asked for them. It is what both the apply row and the ctrl+s alias call.
func (p *filePickPanel) apply(m *Model) tea.Cmd {
	value := strings.Join(p.picked, ",")
	cb := p.onPick
	m.pop()
	if cb != nil {
		return cb(m, value)
	}
	return nil
}

func (p *filePickPanel) view(m *Model) string {
	lines := []string{p.picker.View()}
	chosen := "(nothing chosen yet)"
	if len(p.picked) > 0 {
		chosen = strings.Join(p.picked, ", ")
	}
	lines = append(lines, "", m.th.dim.Render("chosen: ")+truncateStr(chosen, m.bodyWidth()-10))
	style := m.th.labelBlur
	if p.onApply {
		style = m.th.labelFocus
	}
	hint := "tab to the apply row, then enter"
	if p.onApply {
		hint = "enter apply"
	}
	lines = append(lines, style.Render("▶ apply")+"  "+m.th.dim.Render(hint))
	return strings.Join(lines, "\n")
}
