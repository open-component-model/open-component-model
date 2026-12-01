package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

func init() { commands = append(commands, newMigrateCommand) }

// newMigrateCommand returns the command that brings the database schema up to date.
func newMigrateCommand(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Bring the database schema to the version of this binary",
		Long: "Bring the database schema to the version of this binary and create the partitions\n" +
			"of the history tables for the current month and the two after it.\n\n" +
			"Migrations only go forward. Running the command again, or while a service process\n" +
			"migrates, does nothing more.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			cfg, err := o.config()
			if err != nil {
				return err
			}
			env, err := server.Open(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, env.Close()) }()

			if err := env.Store.Migrate(cmd.Context()); err != nil {
				return err
			}
			if err := env.Store.EnsurePartitions(cmd.Context()); err != nil {
				return err
			}
			applied, _, err := env.Store.SchemaVersion(cmd.Context())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "database %q on %s is at schema version %d\n",
				env.ODG.Database.Name, env.ODG.Database.Host, applied)
			return err
		},
	}
}

// migrated returns an error that names the remedy when the schema of the database is
// older than this binary needs, or not there at all.
func migrated(ctx context.Context, db *store.Store) error {
	applied, wanted, err := db.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("%w (a database that was never migrated has no schema: run \"odg migrate\" or start a service process first)", err)
	}
	if applied < wanted {
		return fmt.Errorf("the database schema is at version %d and this binary needs version %d: run \"odg migrate\" or start a service process first", applied, wanted)
	}
	return nil
}
