package tui

import (
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// windowMode is which range of the call log the dashboards report on. It is
// stored as a mode instead of two dates on purpose: the limits are resolved on
// every refresh, so a TUI left open overnight rolls over to the new day by
// itself instead of freezing on the day it was started.
type windowMode string

const (
	windowToday     windowMode = "today"
	windowYesterday windowMode = "yesterday"
	windowLast7     windowMode = "last7"
	windowLast30    windowMode = "last30"
	windowAll       windowMode = "all"
	windowCustom    windowMode = "custom"
)

// dayLayout is the spelling the operator types for a custom bound. It is read
// as a whole UTC day, the same way `goivr export --since/--until` reads one.
const dayLayout = "2006-01-02"

// dateWindow is the selected range. Default is always today, and nothing about
// it is persisted: every session starts on the current day.
//
// All arithmetic is UTC. The store persists timestamps in the fixed-width UTC
// layout, so a UTC day is the only range that can be compared with them as
// plain text without a conversion anywhere.
type dateWindow struct {
	mode  windowMode
	since string // custom only, YYYY-MM-DD, inclusive
	until string // custom only, YYYY-MM-DD, inclusive
}

// defaultWindow is the window every session starts on.
func defaultWindow() dateWindow { return dateWindow{mode: windowToday} }

// resolve turns the selection into the absolute range the store filters on.
// A zero bound means that side is open, so windowAll is the zero Window and the
// aggregates fall back to the whole history.
func (w dateWindow) resolve(now time.Time) store.Window {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	nextDay := today.AddDate(0, 0, 1)
	switch w.mode {
	case windowYesterday:
		return store.Window{Since: today.AddDate(0, 0, -1), Until: today}
	case windowLast7:
		return store.Window{Since: today.AddDate(0, 0, -6), Until: nextDay}
	case windowLast30:
		return store.Window{Since: today.AddDate(0, 0, -29), Until: nextDay}
	case windowAll:
		return store.Window{}
	case windowCustom:
		var out store.Window
		if day, ok := parseWindowDay(w.since); ok {
			out.Since = day
		}
		if day, ok := parseWindowDay(w.until); ok {
			// The typed day is inclusive, so the exclusive upper bound is its
			// next midnight: "until 2026-06-01" has to include that whole day.
			out.Until = day.AddDate(0, 0, 1)
		}
		return out
	case windowToday:
		return store.Window{Since: today, Until: nextDay}
	}
	return store.Window{}
}

// key identifies the window for the aggregate caches: two selections that
// resolve to the same range share a cache entry, and changing the selection
// always misses, so a cached ranking can never be painted under a new label.
func (w dateWindow) key(now time.Time) string {
	r := w.resolve(now)
	return r.SinceStamp() + "|" + r.UntilStamp()
}

// label is what the headers print so the operator always knows which range the
// numbers below belong to.
func (w dateWindow) label(now time.Time) string {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch w.mode {
	case windowToday:
		return "today " + today.Format(dayLayout)
	case windowYesterday:
		return "yesterday " + today.AddDate(0, 0, -1).Format(dayLayout)
	case windowLast7:
		return "last 7 days"
	case windowLast30:
		return "last 30 days"
	case windowCustom:
		lo, hi := w.since, w.until
		if lo == "" {
			lo = "start"
		}
		if hi == "" {
			hi = "now"
		}
		return lo + " .. " + hi
	default:
		return "all history"
	}
}

// parseWindowDay reads a typed YYYY-MM-DD as the midnight that opens that UTC
// day. An empty or malformed value reports false, which the callers read as an
// open bound.
func parseWindowDay(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation(dayLayout, raw, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// windowPanel is the modal behind the global window key: one row per preset
// plus a custom range that chains the two date prompts. Like confirmPanel it
// closes before it runs the choice, so the follow-up prompt lands on whatever
// screen opened it.
type windowPanel struct {
	current dateWindow
	now     time.Time
	keys    screenKeys
}

func newWindowPanel(current dateWindow) *windowPanel {
	p := &windowPanel{current: current, now: time.Now().UTC()}
	p.keys = hints(
		group(
			key.NewBinding(key.WithKeys("t"), key.WithHelp("t", "today")),
			key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "yesterday")),
			key.NewBinding(key.WithKeys("7"), key.WithHelp("7", "last 7 days")),
			key.NewBinding(key.WithKeys("3"), key.WithHelp("3", "last 30 days")),
			key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "all history")),
			key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "custom range")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		),
	)
	return p
}

func (p *windowPanel) capturesKeys() bool     { return true }
func (p *windowPanel) title(*Model) string    { return "time window" }
func (p *windowPanel) init(*Model) tea.Cmd    { return nil }
func (p *windowPanel) refresh(*Model) tea.Cmd { return nil }
func (p *windowPanel) help(*Model) screenKeys { return p.keys }

func (p *windowPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	if k.String() == "esc" {
		return m.pop()
	}
	presets := map[string]dateWindow{
		"t": {mode: windowToday},
		"y": {mode: windowYesterday},
		"7": {mode: windowLast7},
		"3": {mode: windowLast30},
		"a": {mode: windowAll},
	}
	if w, ok := presets[k.String()]; ok {
		m.pop()
		return m.setWindow(w)
	}
	if k.String() == "c" {
		m.pop()
		return m.push(newPromptPanel("window start (YYYY-MM-DD, empty = open)", "2026-06-01", p.current.since,
			func(mm *Model, since string) tea.Cmd {
				return mm.push(newPromptPanel("window end (YYYY-MM-DD, inclusive, empty = open)", "2026-06-15", p.current.until,
					func(mmm *Model, until string) tea.Cmd {
						w, ok := customWindow(since, until)
						if !ok {
							mmm.setBanner(bannerErr, "window not changed: enter YYYY-MM-DD dates with the start before the end")
							return nil
						}
						return mmm.setWindow(w)
					}))
			}))
	}
	return nil
}

// customWindow validates a typed range the way `export --since/--until` does,
// but in whole UTC days. An empty side stays open, a malformed date or a
// reversed pair is refused (ok=false) so the caller can keep the window it had.
func customWindow(since, until string) (dateWindow, bool) {
	since, until = strings.TrimSpace(since), strings.TrimSpace(until)
	lo, loOK := parseWindowDay(since)
	hi, hiOK := parseWindowDay(until)
	if since != "" && !loOK {
		return dateWindow{}, false
	}
	if until != "" && !hiOK {
		return dateWindow{}, false
	}
	if loOK && hiOK && !lo.Before(hi) {
		return dateWindow{}, false
	}
	if !loOK && !hiOK {
		// Both sides empty is "all history": there is no range to show.
		return dateWindow{mode: windowAll}, true
	}
	return dateWindow{mode: windowCustom, since: since, until: until}, true
}

// windowChoices is the ordered list of presets the modal prints, kept next to
// the keymap so the list and the keys cannot drift apart.
var windowChoices = []struct {
	key  string
	mode windowMode
	text string
}{
	{"t", windowToday, "today"},
	{"y", windowYesterday, "yesterday"},
	{"7", windowLast7, "last 7 days"},
	{"3", windowLast30, "last 30 days"},
	{"a", windowAll, "all history (whole call_logs)"},
	{"c", windowCustom, "custom range (two YYYY-MM-DD dates, UTC days)"},
}

func (p *windowPanel) view(m *Model) string {
	lines := []string{
		"Statistics below the selector cover dial attempts started inside this window.",
		"Lead states (PENDING, BUSY, FAILED…) are always the current queue, not a window.",
		"",
		"  active: " + p.current.label(p.now),
		"",
	}
	for _, c := range windowChoices {
		mark := " "
		if c.mode == p.current.mode {
			mark = "●"
		}
		lines = append(lines, "  "+m.th.modalChoice.Render(padRight(c.key, 4))+" "+c.text+"  "+mark)
	}
	return m.th.modal.Render(strings.Join(lines, "\n"))
}
