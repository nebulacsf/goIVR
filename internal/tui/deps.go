// Package tui implements `goivr tui`: an interactive terminal front-end for the
// whole CLI.
//
// It holds no business logic of its own. Dashboards read the *store.Store
// directly, and every mutation is executed through the Bridge, which runs the
// real cobra command in-process and captures its output. That is what keeps the
// guards of the CLI (reset --force, lists delete with INTERESTED_1 leads, setup
// --dry-run, run without an ACTIVE list) in force when the action comes from a
// keystroke instead of a shell.
package tui

import (
	"context"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// FlagSpec is the widget-neutral description of one cobra flag, taken from
// pflag by introspection so that a flag added to a command shows up in its form
// without touching this package.
type FlagSpec struct {
	Name      string
	Shorthand string
	Type      string // pflag Value.Type(): bool, string, int, duration, stringSlice, stringArray
	Usage     string
	Default   string
	Global    bool
}

// CommandSpec is one command of the CLI tree: its path, its flags and the names
// of its subcommands.
type CommandSpec struct {
	Path        []string
	Short       string
	Flags       []FlagSpec
	Subcommands []string
}

// Result is what one bridged command produced: the captured streams and the
// error exactly as cobra returned it.
type Result struct {
	Args   []string
	Stdout string
	Stderr string
	Err    error
}

// Bridge executes CLI commands in-process and introspects the command tree.
type Bridge interface {
	Run(args []string) Result
	Commands() []CommandSpec
	Flags(path ...string) []FlagSpec
}

// Deps is the whole contract between internal/cli and this package: cli
// resolves the store, the executable path and the bridge and hands them over,
// so this package never imports cli.
type Deps struct {
	Store   *store.Store
	DBPath  string
	Version string
	// Exe is the path of the running binary: the run screen starts `goivr run`
	// from it as a supervised child process.
	Exe    string
	Bridge Bridge
	// HeartbeatTTL is how long a run_state row is still believed to belong to a
	// live process. It is injected so the TUI and `status --watch` cannot
	// disagree about what "a run is marking" means.
	HeartbeatTTL time.Duration
}

// queryTimeout bounds every read the dashboards issue, so a busy database
// cannot freeze the event loop for long.
const queryTimeout = 5 * time.Second

// aggregateTimeout is the budget of the whole-table aggregates a dashboard
// issues (the hangup-cause ranking). They walk more rows than the point reads
// queryTimeout bounds, so they get their own, longer deadline: a ranking that
// takes a few seconds must not fail the refresh that asked for it.
const aggregateTimeout = 30 * time.Second

// causesCacheTTL is how long the hangup-cause ranking is reused before it is
// asked again. It mirrors the constant of the same name in `status --watch`,
// so the CLI and the TUI refresh the ranking at the same cadence instead of
// the TUI recomputing a whole-table aggregate every two seconds.
const causesCacheTTL = 30 * time.Second

// campaignsCacheTTL is how long the counters of the root screen are reused
// before Store.ListCampaigns is asked again. That query aggregates every lead,
// call_log and webhook row of the database, so it is the heaviest read the TUI
// issues; the run heartbeats, which are what has to be fresh, keep their own
// read on every tick.
const campaignsCacheTTL = 30 * time.Second

// queryContext is the context of one dashboard read.
func (d Deps) queryContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), queryTimeout)
}

// aggregateContext derives the context of one aggregate read. It deliberately
// does not inherit the short deadline of the refresh around it, so the slow
// read keeps its own budget; stale answers are still discarded by the key in
// dataMsg, not by cancelling the query.
func aggregateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), aggregateTimeout)
}

// fetch runs one dashboard read off the event loop. The key in the returned
// dataMsg lets the panel that asked ignore an answer that belongs to a query it
// is no longer waiting for (a slow read from a screen the operator already
// left).
func fetch[T any](key string, fn func(ctx context.Context) (T, error)) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		v, err := fn(ctx)
		return dataMsg{key: key, data: v, err: err}
	}
}

// bridgeCmd executes a CLI command through the bridge from a tea.Cmd, so the
// event loop keeps drawing while the command works.
func bridgeCmd(b Bridge, label string, args []string) tea.Cmd {
	return func() tea.Msg {
		return cmdDoneMsg{label: label, res: b.Run(args)}
	}
}
