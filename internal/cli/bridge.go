package cli

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"goivr/internal/tui"
)

// The bridge executes real cobra commands inside the running process, so the
// TUI never reimplements a validation, a guard or a message: `reset` still
// refuses to touch transient leads without --force, `lists delete` still refuses
// a list with INTERESTED_1 leads, `setup --dry-run` still prints without
// writing, and `run` still refuses a campaign with no ACTIVE list.
//
// Every call builds a fresh command tree and opens its own short-lived
// *store.Store (in PersistentPreRunE, closed in PersistentPostRunE), which is
// exactly what a terminal invocation does. Nothing leaks from one call to the
// next, and the coexistence with a live `run` writer is the same WAL +
// busy_timeout=5000 reader/writer overlap `status --watch` already relies on.

// bridgeOptions carries the global flags the TUI was started with, so a command
// driven from a form sees the same database, log level and log format as typing
// it in a shell.
type bridgeOptions struct {
	dbPath string
	debug  bool
	logLvl string
	logFmt string
}

// bridge implements tui.Bridge.
type bridge struct {
	opts bridgeOptions
}

func newBridge(opts bridgeOptions) *bridge { return &bridge{opts: opts} }

// bridgedOut lists the commands the bridge refuses to execute: `run` blocks for
// the whole campaign and must go through the supervised child process, and
// `tui` would recurse into a second event loop.
var bridgedOut = map[string]string{
	"run": "run is started as a supervised child process from the run screen, not through the command bridge",
	"tui": "tui cannot be started from inside the TUI",
}

// watchRefusal explains why `status --watch` is not run in-process. The flag
// turns the command into an endless redraw loop with its own signal handler and
// frame: inside Bubble Tea it would never return, the captured-output screen
// would never open, and its SIGINT handler would fight the interface's own
// keyboard handling for Ctrl-C.
const watchRefusal = "status --watch is not run inside the TUI: it redraws a terminal frame in an endless loop. " +
	"Drop --watch to read the dashboard once, or watch the campaign from the Overview tab (it refreshes by itself), " +
	"or run `goivr status --campaign <name> --watch` in a terminal outside the interface"

// wantsWatch reports whether the arguments of a `status` invocation turn the
// command into a redraw loop. Both `--watch` and its explicit form are matched,
// with the shorthand pflag also accepts.
func wantsWatch(args []string) bool {
	for _, a := range args[1:] {
		switch {
		case a == "--watch", a == "-w":
			return true
		case strings.HasPrefix(a, "--watch="):
			// --watch=false is a plain one-shot read and must keep working.
			v := strings.TrimPrefix(a, "--watch=")
			return !strings.EqualFold(v, "false") && v != "0"
		case a == "--":
			// Everything after the terminator is positional; status takes none.
			return false
		}
	}
	return false
}

// Run executes `args` (the command path followed by its flags) and captures both
// streams. The error is returned exactly as the command produced it, so the TUI
// shows the message a terminal would have shown.
func (b *bridge) Run(args []string) tui.Result {
	res := tui.Result{Args: append([]string{}, args...)}
	if len(args) == 0 {
		res.Err = fmt.Errorf("no command given")
		return res
	}
	if reason, ok := bridgedOut[args[0]]; ok {
		res.Err = fmt.Errorf("%s: %s", args[0], reason)
		return res
	}
	if args[0] == "status" && wantsWatch(args) {
		res.Err = fmt.Errorf("%s", watchRefusal)
		return res
	}
	var stdout, stderr bytes.Buffer
	root, a := buildRootCommand(rootOptions{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &stderr,
		dbPath: b.opts.dbPath,
		debug:  b.opts.debug,
		logLvl: b.opts.logLvl,
		logFmt: b.opts.logFmt,
	})
	root.SetArgs(args)
	res.Err = root.Execute()
	// cobra runs PersistentPostRunE only on success, so a command that returned
	// an error would leave its SQLite handle open. Closing it here keeps the
	// bridge from leaking one connection per failed action.
	if a.st != nil {
		if err := a.st.Close(); err != nil && res.Err == nil {
			res.Err = err
		}
		a.st = nil
	}
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	return res
}

// tree builds a throwaway command tree used only for introspection. No RunE is
// executed while reading it, so the streams only need to be valid writers.
func (b *bridge) tree() *cobra.Command {
	root, _ := buildRootCommand(rootOptions{
		stdin:  strings.NewReader(""),
		stdout: io.Discard,
		stderr: io.Discard,
		dbPath: b.opts.dbPath,
		debug:  b.opts.debug,
		logLvl: b.opts.logLvl,
		logFmt: b.opts.logFmt,
	})
	return root
}

// hiddenCommands are the commands the TUI builds no form for: `run` is the
// supervisor screen, `tui` is this process and `version` has nothing to
// configure.
var hiddenCommands = map[string]bool{"run": true, "tui": true, "version": true}

// Commands walks the tree and returns every command the TUI can offer, with the
// flags pflag itself reports. A flag added to a command later appears here with
// no change to this package.
func (b *bridge) Commands() []tui.CommandSpec {
	root := b.tree()
	globals := globalFlagNames(root)
	var out []tui.CommandSpec
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		for _, sub := range c.Commands() {
			name := sub.Name()
			if name == "help" || name == "completion" {
				continue
			}
			if len(path) == 0 && hiddenCommands[name] {
				continue
			}
			p := append(append([]string{}, path...), name)
			spec := tui.CommandSpec{Path: p, Short: sub.Short}
			for _, child := range sub.Commands() {
				if child.Name() == "help" || child.Name() == "completion" {
					continue
				}
				spec.Subcommands = append(spec.Subcommands, child.Name())
			}
			if sub.Runnable() {
				spec.Flags = flagsOf(sub, globals)
			}
			out = append(out, spec)
			walk(sub, p)
		}
	}
	walk(root, nil)
	return out
}

// Flags returns the flags of one command path, globals included (marked as
// such so the forms can hide them).
func (b *bridge) Flags(path ...string) []tui.FlagSpec {
	root := b.tree()
	cmd := root
	for _, name := range path {
		var next *cobra.Command
		for _, sub := range cmd.Commands() {
			if sub.Name() == name {
				next = sub
				break
			}
		}
		if next == nil {
			return nil
		}
		cmd = next
	}
	return flagsOf(cmd, globalFlagNames(root))
}

// flagsOf lists the local and inherited flags of one command in name order,
// skipping the synthetic --help.
func flagsOf(cmd *cobra.Command, globals map[string]bool) []tui.FlagSpec {
	var out []tui.FlagSpec
	collect := func(f *pflag.Flag) {
		if f.Name == "help" {
			return
		}
		out = append(out, tui.FlagSpec{
			Name:      f.Name,
			Shorthand: f.Shorthand,
			Type:      f.Value.Type(),
			Usage:     f.Usage,
			Default:   f.DefValue,
			Global:    globals[f.Name],
		})
	}
	cmd.NonInheritedFlags().VisitAll(collect)
	cmd.InheritedFlags().VisitAll(collect)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// globalFlagNames are the persistent flags of the root: the only ones the TUI
// owns and hides from the per-command forms.
func globalFlagNames(root *cobra.Command) map[string]bool {
	names := map[string]bool{}
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) { names[f.Name] = true })
	return names
}
