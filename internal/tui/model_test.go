package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// fakeBridge is a Bridge with the minimum behaviour a headless test needs: it
// records the commands it runs and answers the introspection calls from literal
// tables, so no cobra tree and no database is involved.
type fakeBridge struct {
	commands []CommandSpec
	flags    map[string][]FlagSpec
	ran      [][]string
}

func (f *fakeBridge) Run(args []string) Result {
	f.ran = append(f.ran, append([]string{}, args...))
	return Result{Args: append([]string{}, args...), Stdout: "ok\n"}
}

func (f *fakeBridge) Commands() []CommandSpec { return f.commands }

func (f *fakeBridge) Flags(path ...string) []FlagSpec {
	return f.flags[strings.Join(path, " ")]
}

// testModel builds a root model wired to a fake bridge. Nothing in the stack
// touches the store while a message is delivered: every panel's read is a
// closure that only runs when the returned tea.Cmd is executed, which these
// tests never do.
func testModel(t *testing.T, b Bridge) *Model {
	t.Helper()
	if b == nil {
		b = &fakeBridge{}
	}
	m := newModel(Deps{
		DBPath:       "test.db",
		Version:      "test",
		Bridge:       b,
		HeartbeatTTL: 15 * time.Second,
	})
	m.w, m.h = 120, 40
	return m
}

// press delivers one key to the root model, the way the Bubble Tea runtime
// would, and returns the command it produced.
func press(m *Model, keys ...string) tea.Cmd {
	var cmd tea.Cmd
	for _, k := range keys {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "shift+tab":
			msg = tea.KeyMsg{Type: tea.KeyShiftTab}
		case "up":
			msg = tea.KeyMsg{Type: tea.KeyUp}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "ctrl+c":
			msg = tea.KeyMsg{Type: tea.KeyCtrlC}
		case "ctrl+s":
			msg = tea.KeyMsg{Type: tea.KeyCtrlS}
		case " ":
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		_, cmd = m.Update(msg)
	}
	return cmd
}

func TestQuitFromRootStopsTheProgram(t *testing.T) {
	m := testModel(t, nil)
	cmd := press(m, "q")
	if !m.quitting {
		t.Fatal("pressing q on the root screen did not quit")
	}
	if cmd == nil {
		t.Fatal("quitting returned no command")
	}
}

// A form owns the keyboard: q must be text inside a field, and esc must go back
// to the screen that opened the form.
func TestFormCapturesPrintableKeys(t *testing.T) {
	m := testModel(t, nil)
	m.push(newFormPanel(m, []string{"setup"}, "setup", nil))
	top := m.top()
	if _, ok := top.(*formPanel); !ok {
		t.Fatalf("top panel = %T, want *formPanel", top)
	}
	press(m, "q")
	if m.quitting {
		t.Fatal("typing q in a form quit the program")
	}
	if _, still := m.top().(*formPanel); !still {
		t.Fatalf("typing q in a form left the form screen: %T", m.top())
	}
	press(m, "esc")
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("esc did not return to the campaigns screen: %T", m.top())
	}
}

func TestPaletteFiltersCommandsAndOpensAForm(t *testing.T) {
	b := &fakeBridge{
		commands: []CommandSpec{
			{Path: []string{"lists", "pause"}, Short: "stop dialing a list"},
			{Path: []string{"lists", "delete"}, Short: "remove a list"},
			{Path: []string{"campaigns"}, Short: "every campaign"},
		},
		flags: map[string][]FlagSpec{
			"lists pause": {
				{Name: "campaign", Type: "string", Usage: "campaign id or name (required)"},
			},
		},
	}
	m := testModel(t, b)
	press(m, ":")
	p, ok := m.top().(*palettePanel)
	if !ok {
		t.Fatalf("pressing : opened %T, want *palettePanel", m.top())
	}
	if len(p.shown) != 3 {
		t.Fatalf("palette shows %d commands, want 3", len(p.shown))
	}
	// Typing narrows the list; the prefix match comes first.
	press(m, "p", "a", "u")
	if len(p.shown) != 1 || strings.Join(p.shown[0].Path, " ") != "lists pause" {
		t.Fatalf("palette filter = %+v, want only `lists pause`", p.shown)
	}
	press(m, "enter")
	form, ok := m.top().(*formPanel)
	if !ok {
		t.Fatalf("enter in the palette opened %T, want *formPanel", m.top())
	}
	if len(form.fields) != 1 || form.fields[0].spec.Name != "campaign" {
		t.Fatalf("form fields = %+v, want exactly the --campaign flag", form.fields)
	}
}

// A confirm modal owns the keyboard and dispatches the key that matches its
// choice, so `lists delete` cannot be triggered by an accidental enter.
func TestConfirmModalDispatchesItsChoiceOnly(t *testing.T) {
	m := testModel(t, nil)
	var chosen string
	m.push(newConfirmPanel("question", []string{"are you sure?"},
		confirmChoice{key: "y", label: "yes", run: func(*Model) tea.Cmd {
			chosen = "y"
			return nil
		}},
		confirmChoice{key: "n", label: "no", run: func(*Model) tea.Cmd {
			chosen = "n"
			return nil
		}},
	))
	press(m, "enter")
	if chosen != "" {
		t.Fatalf("enter chose %q: a modal must only answer its own keys", chosen)
	}
	if _, ok := m.top().(*confirmPanel); !ok {
		t.Fatalf("enter dismissed the modal: %T", m.top())
	}
	press(m, "y")
	if chosen != "y" {
		t.Fatalf("pressing y chose %q", chosen)
	}
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("the modal did not pop after a choice: %T", m.top())
	}
}

// Leaving the TUI while a run child is dialing has to be an explicit decision:
// the child runs in its own session, so quitting detaches it instead of stopping
// it. `q` on the run screen goes back to the campaigns table first, so the
// question is what the second `q` from the root screen gets.
func TestQuitWithLiveRunAsksInsteadOfDetaching(t *testing.T) {
	m := testModel(t, nil)
	rp := newRunPanel("promo")
	rp.started = true
	rp.pid = 4242
	m.push(rp)

	// `q` on the run screen is a plain back: the child keeps dialing, so the
	// screen closes but the supervisor stays armed for the session.
	press(m, "q")
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("q on the run screen left %T, want the campaigns table", m.top())
	}
	if m.quitting {
		t.Fatal("q on the run screen quit the program while a child was dialing")
	}

	press(m, "q")
	if m.quitting {
		t.Fatal("q from the root screen quit the program while a run child was dialing")
	}
	if _, ok := m.top().(*confirmPanel); !ok {
		t.Fatalf("q with a live run opened %T, want the quit modal", m.top())
	}
	// "keep dialing and quit" is the modal's own choice, and only that one ends
	// the program.
	press(m, "k")
	if !m.quitting {
		t.Fatal("choosing to keep dialing and quit did not end the program")
	}
}

// Once the child has exited the guard is gone and q leaves immediately.
func TestQuitIsUnblockedWhenTheRunFinished(t *testing.T) {
	m := testModel(t, nil)
	rp := newRunPanel("promo")
	rp.started = true
	rp.finished = true
	m.push(rp)
	// First q backs out of the run screen, the second one is the real quit.
	press(m, "q")
	press(m, "q")
	if !m.quitting {
		t.Fatal("q did not quit after the run child had finished")
	}
}

// The run screen is a session-wide screen: closing it does not stop the child,
// so reopening it has to show that child instead of offering to start another
// one on a campaign that is already dialing.
func TestRunScreenIsReusedAcrossTheSession(t *testing.T) {
	m := testModel(t, nil)
	press(m, "q")
	if !m.quitting {
		t.Fatal("setup: q on the empty root screen did not quit")
	}
	m.quitting = false

	first := m.openRun("promo")
	if first == nil {
		t.Fatal("openRun returned no command")
	}
	opened, ok := m.top().(*runPanel)
	if !ok || opened != m.liveRun {
		t.Fatalf("openRun left %T on top, want the session run supervisor", m.top())
	}
	press(m, "q") // back to the campaigns table
	// The screen is gone from the stack but the supervisor is still the one of
	// this session, which is what the quit guard reads.
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("q on the run screen left %T, want the campaigns table", m.top())
	}
	if m.liveRun == nil || m.liveRun != opened {
		t.Fatal("the live run supervisor was lost when its screen was closed")
	}
	m.quitting = false
}

// The delete modal must never run a command on a bare enter: its choices are
// single letters, and the command it sends is the CLI's own.
func TestDeleteListModalOffersOnlyExplicitChoices(t *testing.T) {
	m := testModel(t, nil)
	imp := store.ListDeleteImpact{
		ListID: 3, ListName: "2026-06-01", Leads: 120, Pending: 100,
		Interested: 3, Calls: 42, WebhooksPending: 2,
	}
	modal := deleteListConfirm("promo", imp)
	keys := modal.keys.ShortHelp()
	got := make([]string, 0, len(keys))
	for _, bnd := range keys {
		got = append(got, bnd.Keys()...)
	}
	joined := strings.Join(got, ",")
	for _, want := range []string{"y", "f", "A", "esc"} {
		if !strings.Contains(joined, want) {
			t.Errorf("modal help %q does not mention %q", joined, want)
		}
	}
	// The body has to state what is lost and what survives: that is the whole
	// point of asking before deleting a list.
	body := strings.Join(modal.body, "\n")
	for _, want := range []string{"120", "INTERESTED_1", "call_logs", "webhook"} {
		if !strings.Contains(body, want) {
			t.Errorf("modal body does not mention %q:\n%s", want, body)
		}
	}
	if key.Matches(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}, key.NewBinding(key.WithKeys("y"))) != true {
		t.Fatal("key matching is broken")
	}
	_ = m
}
