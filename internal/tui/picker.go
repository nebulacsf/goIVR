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
// the result back to the form field that asked for it.
type filePickPanel struct {
	field  string
	picker filepicker.Model
	picked []string
	onPick func(m *Model, value string) tea.Cmd
	keys   screenKeys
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
			key.NewBinding(key.WithKeys("ctrl+s"), key.WithHelp("ctrl+s", "apply")),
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
	case "ctrl+s":
		value := strings.Join(p.picked, ",")
		cb := p.onPick
		m.pop()
		if cb != nil {
			return cb(m, value)
		}
		return nil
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

func (p *filePickPanel) view(m *Model) string {
	lines := []string{p.picker.View()}
	chosen := "(nothing chosen yet)"
	if len(p.picked) > 0 {
		chosen = strings.Join(p.picked, ", ")
	}
	lines = append(lines, "", m.th.dim.Render("chosen: ")+truncateStr(chosen, m.bodyWidth()-10))
	lines = append(lines, m.th.dim.Render("enter choose · ctrl+s apply"))
	return strings.Join(lines, "\n")
}
