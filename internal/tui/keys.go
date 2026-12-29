package tui

import (
	"github.com/charmbracelet/bubbles/key"
)

// bindings is the single set of key bindings of the whole TUI. Each screen
// picks the subset it honours for its help line, so help can never promise a
// key the screen does not implement.
type bindings struct {
	Quit        key.Binding
	Back        key.Binding
	Refresh     key.Binding
	HardRefresh key.Binding
	Help        key.Binding
	Palette     key.Binding
	Up          key.Binding
	Down        key.Binding
	Enter       key.Binding
	Tab         key.Binding
	Import      key.Binding
	Export      key.Binding
	Setup       key.Binding
	NewItem     key.Binding
	Create      key.Binding
	Run         key.Binding
	Stop        key.Binding
	Delete      key.Binding
	Pause       key.Binding
	Activate    key.Binding
	Archive     key.Binding
	AllBut      key.Binding
	Filter      key.Binding
	Reset       key.Binding
	SetState    key.Binding
	Webhooks    key.Binding
	Runs        key.Binding
	Maint       key.Binding
	Retry       key.Binding
	Backup      key.Binding
	Prune       key.Binding
	Flush       key.Binding
	Window      key.Binding
}

func newBindings() bindings {
	return bindings{
		Quit:        key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
		Back:        key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		Refresh:     key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
		HardRefresh: key.NewBinding(key.WithKeys("ctrl+r"), key.WithHelp("ctrl+r", "hard refresh")),
		Help:        key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
		Palette:     key.NewBinding(key.WithKeys(":"), key.WithHelp(":", "run a command")),
		Up:          key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
		Down:        key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
		Enter:       key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
		Tab:         key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next tab")),
		Import:      key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "import")),
		Export:      key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "export")),
		Setup:       key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "setup")),
		NewItem:     key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "new")),
		Create:      key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "create campaign")),
		Run:         key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "run")),
		Stop:        key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "stop")),
		Delete:      key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "delete")),
		Pause:       key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "pause")),
		Activate:    key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "activate")),
		Archive:     key.NewBinding(key.WithKeys("A"), key.WithHelp("A", "archive")),
		AllBut:      key.NewBinding(key.WithKeys("P"), key.WithHelp("P", "pause all but last")),
		Filter:      key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "filters")),
		Reset:       key.NewBinding(key.WithKeys("X"), key.WithHelp("X", "reset")),
		SetState:    key.NewBinding(key.WithKeys("S"), key.WithHelp("S", "set state")),
		Webhooks:    key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "webhooks")),
		Runs:        key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "runs")),
		Maint:       key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "maintenance")),
		Retry:       key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "retry dead")),
		Backup:      key.NewBinding(key.WithKeys("b"), key.WithHelp("b", "backup")),
		Prune:       key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "prune dry-run")),
		Flush:       key.NewBinding(key.WithKeys("o"), key.WithHelp("o", "flush now")),
		Window:      key.NewBinding(key.WithKeys("t"), key.WithHelp("t", "time window")),
	}
}

// screenKeys is the bubbles/help keymap of one screen. short is the one-line
// footer; full is what '?' expands.
type screenKeys struct {
	short []key.Binding
	full  [][]key.Binding
}

func (k screenKeys) ShortHelp() []key.Binding  { return k.short }
func (k screenKeys) FullHelp() [][]key.Binding { return k.full }

// hints builds a keymap from a group of bindings: the first group is the
// one-line footer, every group is what '?' expands.
func hints(groups ...[]key.Binding) screenKeys {
	if len(groups) == 0 {
		return screenKeys{}
	}
	return screenKeys{short: groups[0], full: groups}
}

// group is a small helper so a screen can declare one help group per line.
func group(bs ...key.Binding) []key.Binding { return bs }
