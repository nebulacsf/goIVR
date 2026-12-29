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

// readTimeout bounds one dashboard read of the store, so a busy database cannot
// freeze the event loop for long.
//
// It is the budget of a single query, not of a whole refresh: the Overview asks
// six questions in a row and each of them gets its own context (see read), so a
// slow sequence cannot expire the deadline of the queries that follow. It is
// deliberately above busy_timeout(5000) of the store, so waiting for a writer
// surfaces as a slow read instead of a deadline.
const readTimeout = 10 * time.Second

// listsCacheTTL is how long the per-list counters of the Overview are reused.
// ListRows aggregates every lead of the campaign and counts the call_logs of
// each list, so it is the heaviest read of the campaign screen; the live
// counters around it (run_state) keep their own read on every tick.
const listsCacheTTL = 10 * time.Second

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
	return context.WithTimeout(context.Background(), readTimeout)
}

// aggregateContext derives the context of one aggregate read. It deliberately
// does not inherit the short deadline of the refresh around it, so the slow
// read keeps its own budget; stale answers are still discarded by the key in
// dataMsg, not by cancelling the query.
func aggregateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), aggregateTimeout)
}

// read runs one store call of a dashboard sequence with a deadline of its own.
// The Overview asks six questions in a row; sharing one budget made a slow
// reading look like a broken one, because the deadline measured their sum
// instead of each query. Detaching from the parent context is what makes the
// deadline per call: an answer that arrives late is still discarded by the key
// in dataMsg, so cancelling here would only throw away work already done.
func read[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	return fn(cctx)
}

// fetch runs one dashboard read off the event loop. The key in the returned
// dataMsg lets the panel that asked ignore an answer that belongs to a query it
// is no longer waiting for (a slow read from a screen the operator already
// left). The context it hands to fn is the outer budget of the sequence; the
// individual store calls of that sequence derive their own deadline with read.
func fetch[T any](key string, fn func(ctx context.Context) (T, error)) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		v, err := fn(ctx)
		return dataMsg{key: key, data: v, err: err}
	}
}

// bridgeCmd executes a CLI command through the bridge from a tea.Cmd, so the
// event loop keeps drawing while the command works.
//
// It answers in two beats, because a command that takes two minutes (deleting a
// million leads, importing a large CSV, backing up the database) must say it
// started the instant the key is pressed and not two minutes later: the start is
// emitted as its own message before Run is called, and the completion carries
// how long it took. Without the first beat the interface is silent for the whole
// operation, which reads as "the command did not run".
func bridgeCmd(b Bridge, label string, args []string) []tea.Cmd {
	return []tea.Cmd{
		func() tea.Msg {
			return cmdStartMsg{label: label, args: args}
		},
		func() tea.Msg {
			started := time.Now()
			res := b.Run(args)
			return cmdDoneMsg{label: label, res: res, elapsed: time.Since(started)}
		},
	}
}
