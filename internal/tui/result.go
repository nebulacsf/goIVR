package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// resultPanel shows the captured output of one bridged CLI command: the exact
// text the same command would have printed in a shell, plus its status. Enter
// goes back to the screen that launched the action, so a form and its outcome
// behave like a dialog.
type resultPanel struct {
	label string
	res   Result
	lines []string
	top   int
}

func newResultPanel(label string, res Result) *resultPanel {
	return &resultPanel{label: label, res: res, lines: resultLines(label, res)}
}

// resultLines renders the header, the captured streams and the error as plain
// lines. The view scrolls this slice instead of a viewport so a result longer
// than the terminal never pushes the key help off the screen.
func resultLines(label string, res Result) []string {
	status := "OK"
	if res.Err != nil {
		status = "ERROR"
	}
	out := []string{"$ goivr " + strings.Join(res.Args, " "), "status: " + status, ""}
	if body := strings.TrimRight(res.Stdout, "\n"); body != "" {
		out = append(out, strings.Split(body, "\n")...)
	}
	if body := strings.TrimRight(res.Stderr, "\n"); body != "" {
		out = append(out, "")
		out = append(out, strings.Split(body, "\n")...)
	}
	if res.Err != nil {
		out = append(out, "", "error: "+res.Err.Error())
	}
	if len(out) == 3 {
		out = append(out, "(no output)")
	}
	_ = label
	return out
}

func (p *resultPanel) title(*Model) string { return p.label }

func (p *resultPanel) init(*Model) tea.Cmd { return nil }

func (p *resultPanel) refresh(*Model) tea.Cmd { return nil }

func (p *resultPanel) help(*Model) screenKeys {
	return hints([]key.Binding{
		key.NewBinding(key.WithKeys("up", "k", "down", "j"), key.WithHelp("↑/↓", "scroll")),
		key.NewBinding(key.WithKeys("enter", "esc"), key.WithHelp("enter", "back")),
	})
}

func (p *resultPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	switch k.String() {
	case "enter", "esc":
		return m.pop()
	case "up", "k":
		if p.top > 0 {
			p.top--
		}
	case "down", "j":
		if p.top < len(p.lines)-1 {
			p.top++
		}
	case "pgdown":
		p.top += m.bodyHeight()
	case "pgup":
		p.top -= m.bodyHeight()
	case "home", "g":
		p.top = 0
	case "end", "G":
		p.top = len(p.lines) - 1
	}
	return nil
}

func (p *resultPanel) view(m *Model) string {
	height := m.bodyHeight()
	if p.top > len(p.lines)-1 {
		p.top = max(0, len(p.lines)-1)
	}
	end := min(len(p.lines), p.top+height)
	style := m.th.value
	if p.res.Err != nil {
		style = m.th.bannerErr
	}
	visible := make([]string, 0, end-p.top)
	for _, l := range p.lines[p.top:end] {
		visible = append(visible, truncateStr(l, m.bodyWidth()-1))
	}
	return style.Render(strings.Join(visible, "\n"))
}
