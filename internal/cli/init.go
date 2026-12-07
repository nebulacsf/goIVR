package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func newInitCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Create the SQLite database and its schema",
		Long: `Creates the database file (if it does not exist) and applies the schema,
including indexes. The command is idempotent: running it against an existing
database upgrades it in place without touching the data.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			// The store migrates on Open, so reaching this point means the
			// schema is in place; touch the file so `--db` typos surface here
			// rather than on the first import.
			if _, err := os.Stat(st.Path()); err != nil {
				return fmt.Errorf("database file was not created: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "database ready: %s\n", st.Path())
			fmt.Fprintln(cmd.OutOrStdout(), "tables: campaigns, leads, call_logs, webhook_queue")
			return nil
		},
	}
}
