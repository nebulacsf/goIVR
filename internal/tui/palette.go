package tui

import (
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// palettePanel is the `:` screen: every command of the CLI tree, filtered as
// you type, with the same dynamic form any shortcut opens. It is the guarantee
// that the TUI is never a subset of the CLI, even for a command or flag that
// never got a dedicated screen.
type palettePanel struct {
	ti     textinput.Model
	all    []CommandSpec
	shown  []CommandSpec
	cursor int
	top    int
	keys   screenKeys
}

func newPalettePanel(m *Model) *palettePanel {
	ti := textinput.New()
	ti.Prompt = ": "
	ti.Placeholder = "type a command, e.g. lists pause"
	ti.CharLimit = 128
	ti.CursorEnd()

	p := &palettePanel{ti: ti, all: m.deps.Bridge.Commands()}
	p.keys = hints(
		group(
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open form")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		),
		group(
			key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "select")),
		),
	)
	p.filter()
	return p
}

func (p *palettePanel) capturesKeys() bool { return true }

func (p *palettePanel) title(*Model) string { return "command palette" }

func (p *palettePanel) init(*Model) tea.Cmd { return p.ti.Focus() }

func (p *palettePanel) refresh(*Model) tea.Cmd { return nil }

func (p *palettePanel) help(*Model) screenKeys { return p.keys }

// filter keeps the commands that contain every word typed so far, in order of
// how well they match: prefix first, then substring.
func (p *palettePanel) filter() {
	q := strings.ToLower(strings.TrimSpace(p.ti.Value()))
	type scored struct {
		spec  CommandSpec
		score int
	}
	var out []scored
	for _, spec := range p.all {
		name := strings.Join(spec.Path, " ")
		lower := strings.ToLower(name)
		if q == "" {
			out = append(out, scored{spec: spec, score: 0})
			continue
		}
		score := -1
		switch {
		case strings.HasPrefix(lower, q):
			score = 0
		case strings.Contains(lower, q):
			score = 1
		default:
			score = matchWords(lower, q)
		}
		if score >= 0 {
			out = append(out, scored{spec: spec, score: score})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score < out[j].score
		}
		return strings.Join(out[i].spec.Path, " ") < strings.Join(out[j].spec.Path, " ")
	})
	p.shown = make([]CommandSpec, 0, len(out))
	for _, s := range out {
		p.shown = append(p.shown, s.spec)
	}
	if p.cursor >= len(p.shown) {
		p.cursor = max(0, len(p.shown)-1)
	}
}

// matchWords scores a command whose words each appear somewhere in the query.
func matchWords(name, query string) int {
	for _, w := range strings.Fields(query) {
		if !strings.Contains(name, w) {
			return -1
		}
	}
	return 2
}

func (p *palettePanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		var cmd tea.Cmd
		p.ti, cmd = p.ti.Update(msg)
		return cmd
	}
	switch k.String() {
	case "esc":
		return m.pop()
	case "up":
		if p.cursor > 0 {
			p.cursor--
		}
		return nil
	case "down":
		if p.cursor < len(p.shown)-1 {
			p.cursor++
		}
		return nil
	case "enter":
		if len(p.shown) == 0 {
			return nil
		}
		spec := p.shown[p.cursor]
		m.pop()
		return m.push(newFormPanel(m, spec.Path, strings.Join(spec.Path, " "), nil))
	}
	var cmd tea.Cmd
	p.ti, cmd = p.ti.Update(msg)
	p.filter()
	return cmd
}

func (p *palettePanel) view(m *Model) string {
	lines := []string{p.ti.View(), ""}
	if len(p.shown) == 0 {
		return strings.Join(append(lines, m.th.dim.Render("no command matches")), "\n")
	}
	height := m.bodyHeight() - 2
	if height < 3 {
		height = 3
	}
	if p.cursor < p.top {
		p.top = p.cursor
	}
	if p.cursor >= p.top+height {
		p.top = p.cursor - height + 1
	}
	if p.top > len(p.shown)-1 {
		p.top = max(0, len(p.shown)-height)
	}
	end := min(len(p.shown), p.top+height)
	for i := p.top; i < end; i++ {
		name := strings.Join(p.shown[i].Path, " ")
		short := truncateStr(p.shown[i].Short, max(10, m.bodyWidth()-30))
		if i == p.cursor {
			lines = append(lines, m.th.activeRow.Render("› "+padRight(name, 22))+"  "+m.th.dim.Render(short))
			continue
		}
		lines = append(lines, "  "+padRight(name, 22)+"  "+m.th.dim.Render(short))
	}
	return strings.Join(lines, "\n")
}
