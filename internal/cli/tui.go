package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"goivr/internal/tui"
)

// newTuiCmd is the entry point of the interactive front-end. It owns no logic:
// it validates that it was given a terminal, hands the already-open store, the
// database path, the bridge and the running binary's path to internal/tui, and
// lets the Bubble Tea program drive the same commands the shell would have
// driven.
func newTuiCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "Full-screen interactive interface over every goivr command",
		Long: `Opens a full-screen terminal interface that covers the whole CLI: every
command and every flag is reachable from it, either from the screens (campaigns,
lists, leads, calls, config, run) or from the command palette, which generates a
form from each command's own flags.

It is a front-end, not a second implementation: dashboards read the SQLite
database with the same queries ` + "`status`" + ` uses, and every action runs the real
command in-process so the CLI's guards still decide (reset refuses transient
leads without --force, lists delete refuses a list with INTERESTED_1 leads,
setup --dry-run writes nothing, run refuses a campaign with no ACTIVE list).

` + "`run`" + ` is the one exception: it blocks its process for the whole campaign and
installs its own signal handlers, so the TUI starts it as a supervised child
process (` + "`goivr --db ... run --campaign X --yes`" + `) in a new session. Its output
streams into the run screen, ` + "`stop`" + ` still works from the TUI (or from anywhere
else), and a TUI that exits does not kill the dialer.

The global flags apply to the whole session: --db picks the database (creating
it if it does not exist, exactly like ` + "`init`" + `), and --debug/--log-level set the
logger every command driven from the interface uses.

The interface needs an interactive terminal; with stdout redirected or TERM=dumb
it fails and points at the plain commands, which stay unchanged for scripts,
systemd and cron.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if !isInteractive(cmd.OutOrStdout()) {
				return errors.New("tui needs an interactive terminal (stdout is not a TTY or TERM=dumb): " +
					"use the plain commands instead, e.g. `goivr status --campaign <name> --watch` or `goivr campaigns`")
			}
			exe, err := os.Executable()
			if err != nil {
				// The run screen needs the binary to spawn the child; without a
				// path it can still show everything else, so this is not fatal
				// for opening the interface.
				exe = ""
			}
			bridge := newBridge(bridgeOptions{
				dbPath: a.dbPath,
				debug:  a.debug,
				logLvl: a.logLvl,
				logFmt: a.logFmt,
			})
			err = tui.Run(tui.Deps{
				Store:        st,
				DBPath:       a.dbPath,
				Version:      Version,
				Exe:          exe,
				Bridge:       bridge,
				HeartbeatTTL: runHeartbeatTTL,
			})
			if err != nil {
				return fmt.Errorf("tui: %w", err)
			}
			return nil
		},
	}
}
