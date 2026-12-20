package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// Version is stamped at build time with -ldflags "-X goivr/internal/cli.Version=..."
var Version = "0.1.0"

// app carries the state shared by every subcommand: one SQLite handle opened
// once in PersistentPreRunE and closed on exit, plus the logger.
type app struct {
	dbPath string
	log    *slog.Logger
	st     *store.Store
	logFmt string
	logLvl string
	// debug forces debug logging regardless of --log-level: it is the one
	// switch an operator types when something does not work.
	debug bool
	// errW is where the logger writes. It is a field instead of os.Stderr so a
	// bridged command run from the TUI captures the logs of the command it just
	// executed instead of scribbling on the terminal it is drawing.
	errW io.Writer
}

// rootOptions carries the streams and the global flag values of one command
// tree. Execute uses the process defaults; the TUI bridge builds throwaway trees
// with buffers instead, so a command driven from a form behaves exactly like the
// same command typed in a shell, down to the database it opens and the logger it
// writes.
type rootOptions struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	dbPath string
	debug  bool
	logLvl string
	logFmt string
}

// Execute builds the command tree and runs it, returning a process exit code.
func Execute() int {
	root := newRootCommand()
	if err := root.Execute(); err != nil {
		// cobra already printed flag errors; runtime errors are printed here.
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

// newRootCommand builds the process command tree: the global flags carry their
// regular defaults and the streams are the process ones.
func newRootCommand() *cobra.Command {
	root, _ := buildRootCommand(rootOptions{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		dbPath: defaultDBPath,
		logLvl: "error",
		logFmt: "text",
	})
	return root
}

// defaultDBPath is the --db default, in one place so the bridge can tell an
// inherited value from an untouched one.
const defaultDBPath = "./goivr.db"

// buildRootCommand builds a command tree around the given streams and global
// flag values. The returned tree is independent of every other one: it owns its
// own *app, so two executions never share a database handle or a logger. The
// *app comes back with it so a caller that drives the tree in-process can close
// the database handle when cobra skips PersistentPostRunE, which is what it does
// whenever a command returns an error.
func buildRootCommand(opts rootOptions) (*cobra.Command, *app) {
	if opts.stdin == nil {
		opts.stdin = strings.NewReader("")
	}
	if opts.stdout == nil {
		opts.stdout = io.Discard
	}
	if opts.stderr == nil {
		opts.stderr = io.Discard
	}
	a := &app{
		dbPath: opts.dbPath,
		debug:  opts.debug,
		logLvl: opts.logLvl,
		logFmt: opts.logFmt,
		errW:   opts.stderr,
	}
	root := &cobra.Command{
		Use:   "goivr",
		Short: "High-throughput IVR \"press 1\" dialer driven through Asterisk AMI",
		Long: `goivr originates outbound calls through Asterisk's Manager Interface under a
strict CPS limit and a hard cap on simultaneous channels, detects when the
callee presses 1, persists every lead state in SQLite and delivers an
asynchronous webhook for each interested lead.

Configuration and execution are separate: setup stores the whole campaign in
SQLite and run only reads that row.

A campaign is permanent configuration and a list is one upload of leads, so the
daily workflow is "import a new list, retire the old ones" instead of creating a
campaign per day:

  goivr init
  goivr setup --campaign promo --trunk PJSIP/troncal --cps 5 --max-channels 10
  goivr import --campaign promo --list 2026-06-01 --create-list --file leads.csv
  goivr lists pause --campaign promo --all-but-last   # retire yesterday's
  goivr run --campaign promo            # dials every ACTIVE list, asks for y
  goivr run --campaign promo --yes      # no prompt (systemd, cron)
  goivr status --campaign promo
  goivr lists --campaign promo
  goivr export --campaign promo --only-interested --out interested.csv

Typical flow:
  goivr init
  goivr import --campaign promo --file leads.csv --create
  goivr setup --campaign promo --trunk PJSIP/troncal --cps 5 --max-channels 10
  goivr run --campaign promo            # prints the config and asks for y
  goivr run --campaign promo --yes      # no prompt (systemd, cron)
  goivr status --campaign promo
  goivr export --campaign promo --only-interested --out interested.csv

Inspect and re-run:
  goivr campaigns                     # every campaign with its counters
  goivr campaigns archive --campaign promo   # keep it for the record, stop dialing
  goivr calls --phone 600111222       # audit the calls of one number
  goivr reset --campaign promo        # back to PENDING, INTERESTED_1 kept
  goivr set-state --campaign promo --phone 600111222 --state PENDING

Administration:
  goivr runs                          # one row per execution, with its outcome
  goivr runs show --id 12             # the calls, the reason and who stopped it
  goivr webhooks --state DEAD         # interested leads whose POST gave up
  goivr webhooks retry --campaign promo   # put them back in the queue
  goivr webhooks flush --campaign promo   # deliver them now, without dialing
  goivr db status                     # size, free pages and row counts
  goivr db backup --out copia.db      # consistent hot copy (VACUUM INTO)
  goivr db prune --calls-before 720h --yes  # retention of the audit tables

Logging: with the default level (error) a running campaign prints nothing at
all, so it can be left in screen, in the background or under systemd and polled
with goivr status. --log-level info adds one line per lead transition and a
progress line every 15s; --debug (any command) adds the raw AMI traffic, the
correlation decisions and every delivered webhook, and overrides --log-level.
Logs go to stderr, so stdout stays machine-readable for status and export.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			a.log = newLogger(a.errW, resolveLogLevel(a.debug, a.logLvl), a.logFmt)
			st, err := store.Open(a.dbPath)
			if err != nil {
				return err
			}
			a.st = st
			return nil
		},
		PersistentPostRunE: func(*cobra.Command, []string) error {
			if a.st != nil {
				return a.st.Close()
			}
			return nil
		},
	}

	root.PersistentFlags().StringVar(&a.dbPath, "db", defaultDBPath, "path to the SQLite database file")
	root.PersistentFlags().BoolVar(&a.debug, "debug", false, "enable debug logging (overrides --log-level)")
	root.PersistentFlags().StringVar(&a.logLvl, "log-level", "error", "log level: debug, info, warn, error (default error: only failures are printed)")
	root.PersistentFlags().StringVar(&a.logFmt, "log-format", "text", "log format: text or json")
	// Registering a flag writes its default into the bound variable, which here
	// is the *app the whole tree shares: the values handed in through options
	// would be silently replaced by the defaults. Setting the flags back to the
	// requested values restores them without touching the defaults the help and
	// the TUI introspection read, so `--db /tmp/x` really opens /tmp/x and the
	// bridge's session database is the one a form's command writes to.
	for name, value := range map[string]string{
		"db":         opts.dbPath,
		"log-level":  opts.logLvl,
		"log-format": opts.logFmt,
	} {
		if err := root.PersistentFlags().Set(name, value); err != nil {
			// The names are literals and the values come from CLI flags that
			// were already validated, so this cannot fail; keeping the default
			// is the only sensible fallback if it ever does.
			continue
		}
	}
	if opts.debug {
		a.debug = true
	}
	// The streams belong to the tree, not to each command: cobra resolves
	// OutOrStdout/ErrOrStderr/InOrStdin up the parent chain, so setting them on
	// the root is what makes a bridged command write into the capture buffers
	// instead of the terminal the TUI is drawing on.
	root.SetIn(opts.stdin)
	root.SetOut(opts.stdout)
	root.SetErr(opts.stderr)

	root.AddCommand(
		newInitCmd(a),
		newImportCmd(a),
		newSetupCmd(a),
		newRunCmd(a),
		newStopCmd(a),
		newStatusCmd(a),
		newCampaignsCmd(a),
		newListsCmd(a),
		newLeadsCmd(a),
		newCallsCmd(a),
		newLookupCmd(a),
		newResetCmd(a),
		newSetStateCmd(a),
		newExportCmd(a),
		newWebhooksCmd(a),
		newRunsCmd(a),
		newDBCmd(a),
		newTuiCmd(a),
		newVersionCmd(),
	)
	return root, a
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the goivr version",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintf(cmd.OutOrStdout(), "goivr %s\n", Version)
			return nil
		},
	}
}

// resolveLogLevel is the single place that decides the effective level, so the
// precedence between --debug and --log-level cannot drift between commands.
// --debug wins over any --log-level value; without it the level is mapped from
// --log-level, whose default is now error: a normal `run` must not print
// anything while it dials, and --debug or --log-level info brings the
// per-lead trace back.
func resolveLogLevel(debug bool, level string) slog.Level {
	if debug {
		return slog.LevelDebug
	}
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelError
	}
}

// newLogger builds the logger of one command tree. Logs go to stderr so stdout
// stays machine-readable for `status` and `export`.
func newLogger(w io.Writer, lvl slog.Level, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: lvl}
	if strings.EqualFold(format, "json") {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// requireStore guards commands that need the database handle.
func (a *app) requireStore() (*store.Store, error) {
	if a.st == nil {
		return nil, errors.New("database is not open")
	}
	return a.st, nil
}

// rootContext returns the context every command should use for DB work.
func rootContext() context.Context { return context.Background() }
