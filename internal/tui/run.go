package tui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
)

// The run screen owns the one action that cannot go through the in-process
// bridge: `run` blocks its process for the whole campaign and installs its own
// signal handlers. It is started as a supervised child process (`goivr --db ...
// run --campaign X --yes`) in its own session, so its AMI client, its drain
// loop and its webhook dispatcher are exactly the ones a terminal invocation
// gets, and a TUI that dies does not take the dialer down with it.
//
// The child's output goes to a temporary file instead of a pipe on purpose: Go
// kills a process whose stdout gets EPIPE, so a pipe would make the TUI's exit
// capable of killing a live campaign the moment the child logged a line.

// runLogTail is how many lines of child output the panel keeps.
const runLogTail = 400

// runLogInterval is how often the panel re-reads the child's log file. It is
// deliberately faster than the dashboard tick: `--log-level info` lines are what
// the operator opened this screen for.
const runLogInterval = 400 * time.Millisecond

// runLogMsg carries the new lines read from the child's output file.
type runLogMsg struct {
	lines []string
}

// runExitMsg reports that the child process finished.
type runExitMsg struct {
	err    error
	status string
}

// runPanel is the supervisor screen of one `goivr run`.
type runPanel struct {
	campaign string
	// switches the operator can flip before starting; they map to flags the
	// child is launched with.
	levelInfo bool
	debug     bool
	allowDup  bool

	started   bool
	finished  bool
	exitNote  string
	pid       int
	startedAt time.Time
	duration  time.Duration

	logPath string
	logFile *os.File
	offset  int64
	lines   []string
	pending string
	top     int

	stopping bool
	stopNote string

	spin spinner.Model
	keys screenKeys
}

func newRunPanel(campaign string) *runPanel {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	p := &runPanel{campaign: campaign, spin: sp}
	p.keys = hints(
		group(
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "start")),
			key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "stop")),
			key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "log-level info")),
			key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "debug")),
			key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "allow duplicate run")),
		),
		group(
			key.NewBinding(key.WithKeys("up", "k", "down", "j"), key.WithHelp("↑/↓", "scroll log")),
			key.NewBinding(key.WithKeys("q", "esc"), key.WithHelp("q", "back")),
		),
	)
	return p
}

func (p *runPanel) title(*Model) string { return "run " + p.campaign }

// init starts the log ticker: while the panel is open it re-reads the child's
// output file so a started run streams its lines into the view.
func (p *runPanel) init(m *Model) tea.Cmd {
	return p.tickLog()
}

func (p *runPanel) tickLog() tea.Cmd {
	return tea.Tick(runLogInterval, func(time.Time) tea.Msg { return runTickMsg{} })
}

// runTickMsg asks the panel to read whatever the child wrote since the last
// look, and to refresh the drain indicators.
type runTickMsg struct{}

func (p *runPanel) refresh(*Model) tea.Cmd { return nil }

func (p *runPanel) help(*Model) screenKeys { return p.keys }

// blockQuit tells the root model that leaving now would orphan a live run: the
// operator gets an explicit choice instead of silently detaching the dialer.
func (p *runPanel) blockQuit() bool { return p.started && !p.finished }

// livePID is the child's pid while it is running, zero otherwise.
func (p *runPanel) livePID() int {
	if !p.started || p.finished {
		return 0
	}
	return p.pid
}

// childArgs is the command line the child is launched with. It is assembled in
// one place so the flags the supervisor shows are the flags it passes.
func (p *runPanel) childArgs(exe, dbPath string) []string {
	args := []string{exe, "--db", dbPath}
	if p.levelInfo && !p.debug {
		args = append(args, "--log-level", "info")
	}
	if p.debug {
		args = append(args, "--debug")
	}
	args = append(args, "run", "--campaign", p.campaign, "--yes")
	if p.allowDup {
		args = append(args, "--allow-duplicate-run")
	}
	return args
}

// start launches the child process in its own session and opens the log file
// its output is redirected to.
func (p *runPanel) start(m *Model) tea.Cmd {
	if p.started {
		return nil
	}
	f, err := os.CreateTemp("", "goivr-run-*.log")
	if err != nil {
		m.setBanner(bannerErr, "could not create the run log: "+err.Error())
		return nil
	}
	args := p.childArgs(m.deps.Exe, m.deps.DBPath)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.Stdin = nil
	// A new session detaches the child from the TUI's process group: Ctrl-C on
	// the terminal stops the TUI, and the campaign keeps dialing until `stop` or
	// the end of its lead list.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		f.Close()
		os.Remove(f.Name())
		m.setBanner(bannerErr, "could not start run: "+err.Error())
		return nil
	}
	p.started = true
	p.pid = cmd.Process.Pid
	p.startedAt = time.Now()
	p.logPath = f.Name()
	p.logFile = f
	p.lines = append(p.lines, "$ "+strings.Join(args, " "))
	return tea.Batch(p.wait(cmd), p.tickLog(), p.spin.Tick)
}

// wait reaps the child in a goroutine and turns its exit into a message.
func (p *runPanel) wait(cmd *exec.Cmd) tea.Cmd {
	return func() tea.Msg {
		err := cmd.Wait()
		note := "exit code 0"
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				note = fmt.Sprintf("exit code %d", exitErr.ExitCode())
			} else {
				note = err.Error()
			}
		}
		return runExitMsg{err: err, status: note}
	}
}

// readNewLog reads whatever the child appended since the last look. The file is
// appended to by another process, so a partial last line is kept in pending and
// completed on the next pass.
func (p *runPanel) readNewLog() []string {
	if p.logFile == nil {
		return nil
	}
	f, err := os.Open(p.logPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(p.offset, io.SeekStart); err != nil {
		return nil
	}
	r := bufio.NewReader(f)
	var out []string
	for {
		chunk, err := r.ReadString('\n')
		if chunk != "" {
			p.offset += int64(len(chunk))
			p.pending += chunk
			for {
				idx := strings.IndexByte(p.pending, '\n')
				if idx < 0 {
					break
				}
				out = append(out, strings.TrimRight(p.pending[:idx], "\r"))
				p.pending = p.pending[idx+1:]
			}
		}
		if err != nil {
			break
		}
	}
	if len(out) > 0 {
		p.lines = append(p.lines, out...)
		if len(p.lines) > runLogTail {
			p.lines = p.lines[len(p.lines)-runLogTail:]
		}
	}
	return out
}

// closeLog drops the temporary log file once the child is gone.
func (p *runPanel) closeLog() {
	if p.logFile != nil {
		p.logFile.Close()
		p.logFile = nil
	}
	if p.logPath != "" && p.finished {
		os.Remove(p.logPath)
		p.logPath = ""
	}
}

func (p *runPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case runTickMsg:
		// Keep ticking while the panel lives so a run started later still
		// streams, and re-read the log every pass.
		p.readNewLog()
		return p.tickLog()
	case runExitMsg:
		p.finished = true
		p.duration = time.Since(p.startedAt)
		p.exitNote = msg.status
		p.readNewLog()
		p.closeLog()
		kind := bannerOK
		if msg.err != nil {
			kind = bannerErr
		}
		m.setBanner(kind, "run "+p.campaign+" finished: "+msg.status)
		return nil
	case spinner.TickMsg:
		if !p.stopping {
			return nil
		}
		var cmd tea.Cmd
		p.spin, cmd = p.spin.Update(msg)
		return cmd
	case dataMsg:
		return nil
	case cmdDoneMsg:
		if _, handled := p.handleCmdResult(m, msg); handled {
			return nil
		}
		return nil
	case tea.KeyMsg:
		return p.handleKey(m, msg)
	}
	return nil
}

// handleCmdResult prints the outcome of `stop` (or any other bridged command
// sent from this screen) into the run log instead of replacing the panel: the
// operator wants to keep watching the campaign while it drains.
func (p *runPanel) handleCmdResult(m *Model, msg cmdDoneMsg) (tea.Cmd, bool) {
	p.stopping = false
	p.stopNote = msg.label
	p.lines = append(p.lines, "$ goivr "+strings.Join(msg.res.Args, " "))
	for _, l := range strings.Split(strings.TrimRight(msg.res.Stdout, "\n"), "\n") {
		if l != "" {
			p.lines = append(p.lines, l)
		}
	}
	for _, l := range strings.Split(strings.TrimRight(msg.res.Stderr, "\n"), "\n") {
		if l != "" {
			p.lines = append(p.lines, l)
		}
	}
	if msg.res.Err != nil {
		p.lines = append(p.lines, "error: "+msg.res.Err.Error())
		m.setBanner(bannerErr, msg.label+": "+msg.res.Err.Error())
	} else {
		m.setBanner(bannerOK, msg.label+" done")
	}
	return nil, true
}

func (p *runPanel) handleKey(m *Model, k tea.KeyMsg) tea.Cmd {
	switch {
	case key.Matches(k, key.NewBinding(key.WithKeys("enter"))):
		if !p.started {
			return p.start(m)
		}
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("i"))):
		if p.started {
			m.setBanner(bannerErr, "the child is already running: log-level is fixed at launch")
			return nil
		}
		p.levelInfo = !p.levelInfo
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("d"))):
		if p.started {
			m.setBanner(bannerErr, "the child is already running: --debug is fixed at launch")
			return nil
		}
		p.debug = !p.debug
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("D"))):
		if p.started {
			m.setBanner(bannerErr, "the child is already running: --allow-duplicate-run is fixed at launch")
			return nil
		}
		p.allowDup = !p.allowDup
		if p.allowDup {
			m.setBanner(bannerInfo, "duplicate runs double the real channel count: --max-channels is per process")
		}
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("s"))):
		if p.stopping {
			return nil
		}
		p.stopping = true
		return tea.Batch(
			bridgeCmd(m.deps.Bridge, "stop "+p.campaign, []string{"stop", "--campaign", p.campaign}),
			p.spin.Tick,
		)
	case key.Matches(k, key.NewBinding(key.WithKeys("up", "k"))):
		if p.top > 0 {
			p.top--
		}
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("down", "j"))):
		if p.top < len(p.lines)-1 {
			p.top++
		}
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("pgup"))):
		p.top = max(0, p.top-m.bodyHeight())
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("pgdown"))):
		p.top += m.bodyHeight()
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("home", "g"))):
		p.top = 0
		return nil
	case key.Matches(k, key.NewBinding(key.WithKeys("end", "G"))):
		p.top = max(0, len(p.lines)-1)
		return nil
	}
	return nil
}

func (p *runPanel) view(m *Model) string {
	var head []string
	head = append(head, m.th.subtitle.Render("$ goivr "+strings.Join(p.childArgs(m.deps.Exe, m.deps.DBPath)[1:], " ")))

	switch {
	case !p.started:
		head = append(head, "", m.th.dim.Render("enter starts the run as a child process. It runs in its own session, so closing the TUI does not stop the campaign."))
		head = append(head, "", p.switchLine(m))
	case p.finished:
		head = append(head, "", m.th.bannerOK.Render(fmt.Sprintf("finished: %s (pid %d, %s)", p.exitNote, p.pid, p.duration.Round(time.Second))))
	default:
		state := "dialing"
		if p.stopping {
			state = p.spin.View() + " draining (stop requested)"
		}
		head = append(head, "", m.th.badgeRun.Render(state)+
			m.th.dim.Render(fmt.Sprintf("  pid %d  elapsed %s  log %s", p.pid, time.Since(p.startedAt).Round(time.Second), p.logPath)))
		head = append(head, m.th.dim.Render("output:"))
	}

	height := m.bodyHeight() - len(head) - 1
	if height < 3 {
		height = 3
	}
	logView := p.logView(m, height)
	return strings.Join(head, "\n") + "\n" + logView
}

// switchLine renders the launch switches, marked so the operator sees exactly
// which flags the child will carry.
func (p *runPanel) switchLine(m *Model) string {
	return fmt.Sprintf("log-level info %s   debug %s   allow duplicate run %s",
		boolMark(p.levelInfo), boolMark(p.debug), boolMark(p.allowDup))
}

// logView draws the tail of the child's output, scrolled to p.top.
func (p *runPanel) logView(m *Model, height int) string {
	if len(p.lines) == 0 {
		return m.th.dim.Render("(no output yet)")
	}
	if p.top > len(p.lines)-1 {
		p.top = max(0, len(p.lines)-1)
	}
	end := min(len(p.lines), p.top+height)
	visible := make([]string, 0, end-p.top)
	for _, l := range p.lines[p.top:end] {
		visible = append(visible, truncateStr(l, m.bodyWidth()-1))
	}
	return m.th.value.Render(strings.Join(visible, "\n"))
}
