package tui

import (
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/help"
	tea "github.com/charmbracelet/bubbletea"
)

const (
	// refreshInterval is how often the visible screen re-reads the database.
	// The dashboards are cheap (a handful of aggregates) and the run heartbeat
	// is refreshed every 5 s, so two seconds keeps the screen honest without
	// competing with a dialer writing to the same WAL.
	refreshInterval = 2 * time.Second

	// bannerTTL is how long the result of the last command stays on screen
	// before it is considered old news and disappears.
	bannerTTL = 15 * time.Second
)

// panel is one screen of the stack. The root model owns navigation (push/pop,
// the global keys, the status bar); a panel only draws itself and reacts to the
// keys nobody else claimed.
type panel interface {
	title(m *Model) string
	init(m *Model) tea.Cmd
	refresh(m *Model) tea.Cmd
	update(m *Model, msg tea.Msg) tea.Cmd
	view(m *Model) string
	help(m *Model) screenKeys
}

// keyCapture marks a panel that owns every printable key: a form, a text
// prompt, the file picker. The root model then only intercepts ctrl+c, so the
// operator can type q, r, ? and : inside a field.
type keyCapture interface {
	capturesKeys() bool
}

// tickMsg drives the periodic refresh and the transient banner.
type tickMsg struct{ at time.Time }

// dataMsg carries the result of one asynchronous dashboard read. key tells the
// panel whether the answer belongs to the query it is waiting for, so a slow
// read from a screen the operator already left cannot overwrite the new one.
type dataMsg struct {
	key  string
	data any
	err  error
}

// cmdDoneMsg carries the captured output of one bridged CLI command. silent
// asks the root not to open a result screen: the action already reported itself
// (a table refresh is a better confirmation than a wall of text when the
// command only moved one row).
type cmdDoneMsg struct {
	label  string
	res    Result
	silent bool
}

// bannerKindOf maps a bridged result to the colour of the banner it produces.
func bannerKindOf(res Result) bannerKind {
	if res.Err != nil {
		return bannerErr
	}
	return bannerOK
}

// cmdResultHandler is implemented by a panel that wants to show the outcome of
// a bridged command itself instead of letting the root push a result panel on
// top of it (the run screen prints `stop` into its own log, for instance).
type cmdResultHandler interface {
	handleCmdResult(m *Model, msg cmdDoneMsg) (tea.Cmd, bool)
}

// quitGuard is implemented by a panel that cannot be left silently: the run
// screen owns a live child process, so quitting has to ask what to do with it
// rather than detach it by accident.
type quitGuard interface {
	blockQuit() bool
}

// quitNowMsg ends the program after a command that had to run first, such as
// the `stop` sent from the quit modal.
type quitNowMsg struct{}
type bannerKind int

const (
	bannerInfo bannerKind = iota
	bannerOK
	bannerErr
)

// Model is the root Bubble Tea model: it owns the screen stack, the global
// keymap, the refresh ticker and the status bar.
type Model struct {
	deps Deps
	th   theme
	keys bindings
	help help.Model

	stack []panel
	w, h  int

	showHelp bool

	bannerKind bannerKind
	bannerText string
	bannerAt   time.Time

	// activeCampaign is what the status bar shows as the campaign in focus;
	// it is set by whichever screen opened a campaign.
	activeCampaign string
	lastRefresh    time.Time
	quitting       bool

	// window is the range every windowed aggregate reports on. It lives here
	// because the selector is global: the root screen and every campaign tab
	// read the same one, and the default is always today.
	window dateWindow

	// liveRun is the run supervisor of this session, kept here even after its
	// screen is popped: the child process outlives the screen, so quitting from
	// anywhere in the interface still has to ask what to do with it.
	liveRun *runPanel
}

// Run builds the root model and starts the Bubble Tea program on the alternate
// screen.
func Run(deps Deps) error {
	m := newModel(deps)
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func newModel(deps Deps) *Model {
	h := help.New()
	th := newTheme()
	return &Model{
		deps: deps,
		th:   th,
		keys: newBindings(),
		help: h,
		// The campaigns table is the entry screen; it is the only one that is
		// always meaningful, even against an empty database.
		stack:  []panel{newCampaignsPanel()},
		window: defaultWindow(),
		w:      100,
		h:      30,
	}
}

func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.tick(), m.top().init(m))
}

func (m *Model) tick() tea.Cmd {
	return tea.Tick(refreshInterval, func(t time.Time) tea.Msg { return tickMsg{at: t} })
}

// top returns the panel on the top of the stack.
func (m *Model) top() panel { return m.stack[len(m.stack)-1] }

// push opens a new screen and runs its initial load. A run screen becomes the
// session's live supervisor as soon as it is pushed, so the quit guard is armed
// no matter which screen opened it.
func (m *Model) push(p panel) tea.Cmd {
	m.stack = append(m.stack, p)
	if rp, ok := p.(*runPanel); ok {
		m.liveRun = rp
	}
	m.showHelp = false
	m.help.ShowAll = false
	return p.init(m)
}

// pop closes the current screen and refreshes the one underneath: whatever the
// operator just did probably changed the counters it shows.
func (m *Model) pop() tea.Cmd {
	if len(m.stack) <= 1 {
		return nil
	}
	m.stack = m.stack[:len(m.stack)-1]
	m.showHelp = false
	m.help.ShowAll = false
	return m.top().refresh(m)
}

// reset replaces the whole stack with a single screen. It is how a result
// screen returns to the root without leaving the intermediate screens behind.
func (m *Model) reset(p panel) tea.Cmd {
	m.stack = []panel{p}
	m.showHelp = false
	m.help.ShowAll = false
	return p.init(m)
}

// refresh asks the visible panel for a fresh read.
func (m *Model) refresh() tea.Cmd { return m.top().refresh(m) }

// forceRefresher is a panel whose refresh can bypass its cached aggregate. The
// manual `r` key uses it so the operator never has to wait for a TTL.
type forceRefresher interface {
	refreshForce(m *Model, force bool) tea.Cmd
}

// rowsInvalidator is a panel holding a cached aggregate that a bridged command
// may have invalidated.
type rowsInvalidator interface {
	invalidateRows()
}

// readingReporter is a panel that can tell the status bar a read of the screen
// is in flight: with a busy database the tick fires faster than the query
// returns, and the operator has to see that as slowness and not as a freeze.
type readingReporter interface {
	reading() bool
}

// refreshNow is the manual refresh: like refresh, but bypassing any cache.
func (m *Model) refreshNow() tea.Cmd {
	if f, ok := m.top().(forceRefresher); ok {
		return f.refreshForce(m, true)
	}
	return m.refresh()
}

// setBanner records the outcome of the last action for the bottom of the screen.
func (m *Model) setBanner(kind bannerKind, text string) {
	m.bannerKind = kind
	m.bannerText = strings.TrimSpace(text)
	m.bannerAt = time.Now()
}

// bodyWidth is the drawing width for a panel: the terminal width, clamped so a
// very wide terminal does not stretch the tables across the screen.
func (m *Model) bodyWidth() int {
	w := m.w
	if w <= 0 {
		w = 100
	}
	if w < 40 {
		return w
	}
	if w > 160 {
		return 160
	}
	return w
}

// bodyHeight is how many lines a panel may draw: everything the root adds
// around it (header, banner, footer, status bar) is reserved here so a panel
// never pushes the footer off the screen.
func (m *Model) bodyHeight() int {
	reserved := 6
	if m.bannerText != "" {
		reserved += 2
	}
	h := m.h - reserved
	if h < 5 {
		return 5
	}
	return h
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.help.Width = msg.Width
		return m, nil
	case tickMsg:
		cmds := []tea.Cmd{m.tick()}
		if cmd := m.top().refresh(m); cmd != nil {
			cmds = append(cmds, cmd)
		}
		m.lastRefresh = msg.at
		if m.bannerText != "" && msg.at.Sub(m.bannerAt) > bannerTTL {
			m.bannerText = ""
		}
		return m, tea.Batch(cmds...)
	case cmdDoneMsg:
		// A panel that prints command output itself (the run screen) consumes
		// the message; everywhere else the outcome becomes a result screen, so
		// the operator always sees exactly what the CLI would have printed.
		if h, ok := m.top().(cmdResultHandler); ok {
			if cmd, handled := h.handleCmdResult(m, msg); handled {
				return m, cmd
			}
		}
		m.setBanner(bannerKindOf(msg.res), msg.label)
		// A bridged command just changed the database: whatever aggregate the
		// stack was caching is stale, so the next refresh reads it again.
		for _, p := range m.stack {
			if inv, ok := p.(rowsInvalidator); ok {
				inv.invalidateRows()
			}
		}
		if len(m.stack) > 0 && msg.silent {
			return m, m.refresh()
		}
		return m, m.push(newResultPanel(msg.label, msg.res))
	case quitNowMsg:
		m.quitting = true
		return m, tea.Quit
	case listImpactMsg:
		return m, m.push(deleteListConfirm(msg.campaign, msg.imp))
	case campaignImpactMsg:
		return m, m.push(deleteCampaignConfirm(msg.imp))
	}

	captures := false
	if kc, ok := m.top().(keyCapture); ok {
		captures = kc.capturesKeys()
	}
	if key, ok := msg.(tea.KeyMsg); ok && !captures {
		if cmd, handled := m.handleGlobal(key); handled {
			return m, cmd
		}
	}
	return m, m.top().update(m, msg)
}

// handleGlobal runs the keys that belong to the frame rather than to a panel:
// quitting, going back, the help toggle, the manual refresh and the command
// palette. It reports whether the key was consumed.
func (m *Model) handleGlobal(k tea.KeyMsg) (tea.Cmd, bool) {
	switch k.String() {
	case "ctrl+c":
		return m.requestQuit(), true
	case "esc":
		return m.pop(), true
	case "q":
		if len(m.stack) > 1 {
			return m.pop(), true
		}
		return m.requestQuit(), true
	case "?":
		m.showHelp = !m.showHelp
		m.help.ShowAll = m.showHelp
		return nil, true
	case "r":
		m.setBanner(bannerInfo, "refreshed")
		return m.refreshNow(), true
	case ":":
		if _, open := m.top().(*palettePanel); !open {
			return m.push(newPalettePanel(m)), true
		}
	case "t":
		if _, open := m.top().(*windowPanel); !open {
			return m.push(newWindowPanel(m.window)), true
		}
	}
	return nil, false
}

// setWindow applies the selection the window modal returned: it invalidates the
// cached aggregates of every panel on the stack (the same walk the bridged
// commands do, because a new range makes every cached aggregate stale) and
// re-reads the visible screen immediately so the numbers never lag behind the
// label.
func (m *Model) setWindow(w dateWindow) tea.Cmd {
	m.window = w
	for _, p := range m.stack {
		if inv, ok := p.(rowsInvalidator); ok {
			inv.invalidateRows()
		}
	}
	m.setBanner(bannerInfo, "window: "+w.label(time.Now().UTC()))
	return m.refreshNow()
}

// requestQuit ends the program unless the session owns something that cannot be
// left silently (a `run` child process still dialing). In that case it asks,
// because detaching the dialer by accident is not something an operator should
// discover from `goivr status`.
func (m *Model) requestQuit() tea.Cmd {
	if m.liveRun != nil && m.liveRun.blockQuit() {
		return m.push(quitWithLiveRunModal(m.liveRun))
	}
	m.quitting = true
	return tea.Quit
}

// openRun opens the run screen of a campaign, reusing the supervisor when this
// session already has one for it: the child keeps dialing while its screen is
// closed, and coming back must show that child instead of offering to start a
// second one.
func (m *Model) openRun(campaign string) tea.Cmd {
	if m.liveRun != nil && m.liveRun.campaign == campaign {
		return m.push(m.liveRun)
	}
	rp := newRunPanel(campaign)
	m.liveRun = rp
	return m.push(rp)
}

func (m *Model) View() string {
	if m.quitting {
		return ""
	}
	top := m.top()
	header := m.th.title.Render("goivr "+m.deps.Version) +
		m.th.dim.Render("  ›  ") +
		m.th.subtitle.Render(top.title(m))

	sections := []string{header, "", top.view(m)}
	if m.bannerText != "" {
		sections = append(sections, "", m.renderBanner())
	}
	sections = append(sections, "", m.help.View(top.help(m)))
	sections = append(sections, m.statusBar())
	return strings.Join(sections, "\n")
}

func (m *Model) renderBanner() string {
	style := m.th.bannerOK
	switch m.bannerKind {
	case bannerErr:
		style = m.th.bannerErr
	case bannerInfo:
		style = m.th.subtitle
	}
	text := truncateStr(strings.ReplaceAll(m.bannerText, "\n", " ⏎ "), m.bodyWidth()-2)
	return style.Render(text)
}

// statusBar is the always-visible last line: which database the process is
// talking to, which campaign the current screen belongs to, when the screen
// last re-read the database and the binary version.
func (m *Model) statusBar() string {
	campaign := m.activeCampaign
	if campaign == "" {
		campaign = "-"
	}
	refreshed := "-"
	stale := false
	if !m.lastRefresh.IsZero() {
		age := time.Since(m.lastRefresh)
		refreshed = formatAge(age) + " ago"
		// Two ticks without a refresh means the ticker is late: amber, not red,
		// because the screen still holds the last honest read.
		stale = age > 2*refreshInterval
	}
	parts := []string{
		"db " + m.deps.DBPath,
		"campaign " + campaign,
		"window " + m.window.label(time.Now().UTC()),
		"refreshed " + refreshed,
	}
	// A read still in flight is shown as such: with a busy database the tick
	// fires faster than the query returns, and the operator has to read that as
	// slowness instead of a frozen screen.
	if r, ok := m.top().(readingReporter); ok && r.reading() {
		parts = append(parts, "reading…")
	}
	line := strings.Join(parts, "  ·  ")
	if m.w > 0 {
		line = truncateStr(line, m.w-2)
	}
	if stale {
		// The stale segment is painted inside the bar instead of replacing it,
		// so the layout and the text of the line are exactly the same.
		cut := strings.LastIndex(line, "refreshed ")
		if cut >= 0 {
			return m.th.statusBar.Width(m.w).Render(line[:cut]) +
				m.th.statusAgeWarn.Render(line[cut:])
		}
	}
	return m.th.statusBar.Width(m.w).Render(line)
}
