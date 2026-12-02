package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/spf13/cobra"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
)

// Flags of the import-legacy command.
const (
	flagFrom      = "from"
	flagBatchSize = "batch-size"
	flagDryRun    = "dry-run"
	flagForce     = "force"
)

// sourceCloseTimeout bounds closing the connection to the legacy database.
const sourceCloseTimeout = 5 * time.Second

func init() { commands = append(commands, newImportLegacyCommand) }

// newImportLegacyCommand returns the command that imports the database of an odg-core
// installation.
func newImportLegacyCommand(o *options) *cobra.Command {
	var (
		from      string
		batchSize int
		dryRun    bool
		force     bool
	)
	command := &cobra.Command{
		Use:   "import-legacy",
		Short: "Import the database of an odg-core installation",
		Long: "Import the database of an odg-core installation: the rows of its table artefact_metadata.\n\n" +
			"Findings become findings of the usages they were reported for, scan information becomes\n" +
			"scan history, rescorings become rescorings, and everything the service has no table for\n" +
			"is kept as it is. Then every finding is assessed, and the effective state each imported\n" +
			"finding had in odg-core is recorded as an event.\n\n" +
			"The command runs until the import has finished and logs how far it is. When it is\n" +
			"interrupted, the next run continues after the last batch that was committed. A database\n" +
			"that was imported is not imported again unless --" + flagForce + " is given.\n\n" +
			"--" + flagFrom + " is the URL of the legacy database, postgres://host[:port]/database[?sslmode=...].\n" +
			"Without a user in the URL the login comes from the credentials of the configuration,\n" +
			"by the consumer identity PostgreSQL/v1 of that host, port and database.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withEnvironment(cmd.Context(), o, func(ctx context.Context, cfg *genericv1.Config, env *server.Environment) (err error) {
				if !dryRun {
					// Rescorings are made under the triage policy in force: without a
					// service process having run, the proposed one is put in force here,
					// as a starting process does.
					proposed, err := server.ProposedTriagePolicy(cfg)
					if err != nil {
						return err
					}
					if _, err := env.Store.EnsureTriagePolicy(ctx, proposed, env.Owner); err != nil {
						return err
					}
				}
				source, err := importer.OpenSource(ctx, from, func(ctx context.Context, host string, port int, database string) (string, string, error) {
					return server.DatabaseLogin(ctx, env.Credentials, host, port, database)
				})
				if err != nil {
					return err
				}
				defer func() {
					closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceCloseTimeout)
					defer cancel()
					err = errors.Join(err, source.Close(closeCtx))
				}()

				progress := &importProgress{interval: progressInterval}
				report, err := importer.Run(ctx, importer.Options{
					Store: env.Store, Source: source, Owner: env.Owner,
					BatchSize: batchSize, DryRun: dryRun, Force: force, Progress: progress.report,
				})
				if err != nil {
					return err
				}
				return report.Write(cmd.OutOrStdout())
			})
		},
	}
	command.Flags().StringVar(&from, flagFrom, "", "URL of the legacy database (required)")
	command.Flags().IntVar(&batchSize, flagBatchSize, importer.DefaultBatchSize, "number of rows one transaction imports")
	command.Flags().BoolVar(&dryRun, flagDryRun, false, "read and map every row, write nothing, and print what an import would count")
	command.Flags().BoolVar(&force, flagForce, false, "import a database again that was imported, and start an unfinished import over")
	// Checked before anything is opened.
	command.PreRunE = func(*cobra.Command, []string) error {
		switch {
		case from == "":
			return errors.New("--" + flagFrom + " <url of the legacy database> is required")
		case batchSize < 1:
			return errors.New("--" + flagBatchSize + " must be at least 1")
		case batchSize > maxImportBatchSize:
			return errors.New("--" + flagBatchSize + " is too large: a batch is one transaction")
		default:
			return nil
		}
	}
	return command
}

// maxImportBatchSize bounds the rows of one transaction of an import.
const maxImportBatchSize = 50_000

// importProgress logs how far an import is, at most once per interval.
type importProgress struct {
	interval time.Duration
	last     time.Time
}

func (p *importProgress) report(at importer.Progress) {
	if !p.last.IsZero() && time.Since(p.last) < p.interval {
		return
	}
	p.last = time.Now()
	slog.Info("legacy import", "operation", at.Operation, "phase", at.Phase, "pass", at.Pass,
		"processed", at.Processed, "total", at.Total)
}
