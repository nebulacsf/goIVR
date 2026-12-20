package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// promptPanel asks for one line of text and hands the answer to a callback.
// Filter fields, phone lookups and single-value flags all reuse it, so there is
// one place where typing, editing and cancelling behaves the same.
type promptPanel struct {
	label    string
	ti       textinput.Model
	onSubmit func(m *Model, value string) tea.Cmd
	keys     screenKeys
}

func newPromptPanel(label, placeholder, initial string, onSubmit func(m *Model, value string) tea.Cmd) *promptPanel {
	ti := textinput.New()
	ti.Prompt = "> "
	ti.Placeholder = placeholder
	ti.CharLimit = 256
	ti.SetValue(initial)
	ti.CursorEnd()
	return &promptPanel{
		label:    label,
		ti:       ti,
		onSubmit: onSubmit,
		keys: hints([]key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "apply")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}),
	}
}

// capturesKeys keeps the root model from treating letters typed here as
// navigation keys.
func (p *promptPanel) capturesKeys() bool { return true }

func (p *promptPanel) title(*Model) string { return p.label }

func (p *promptPanel) init(*Model) tea.Cmd { return p.ti.Focus() }

func (p *promptPanel) refresh(*Model) tea.Cmd { return nil }

func (p *promptPanel) help(*Model) screenKeys { return p.keys }

func (p *promptPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		var cmd tea.Cmd
		p.ti, cmd = p.ti.Update(msg)
		return cmd
	}
	switch keyMsg.String() {
	case "enter":
		value := strings.TrimSpace(p.ti.Value())
		cb := p.onSubmit
		m.pop()
		if cb != nil {
			return cb(m, value)
		}
		return nil
	case "esc":
		return m.pop()
	}
	var cmd tea.Cmd
	p.ti, cmd = p.ti.Update(msg)
	return cmd
}

func (p *promptPanel) view(m *Model) string {
	return m.th.labelFocus.Render(p.label) + "\n\n" + p.ti.View() + "\n\n" +
		m.th.dim.Render("enter apply · esc cancel")
}
