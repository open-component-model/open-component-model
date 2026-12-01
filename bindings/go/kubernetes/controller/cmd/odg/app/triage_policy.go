package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

const (
	// activationLease is how long an activation stays with this process after each
	// batch. When the process dies, a scheduler or a rerun takes over after that time.
	activationLease = 2 * time.Minute
	// progressInterval is how often the progress of an activation is logged.
	progressInterval = 10 * time.Second
	// followInterval is how often an activation that another process runs is looked at.
	followInterval = 2 * time.Second
)

func init() { commands = append(commands, newTriagePolicyCommand) }

// newTriagePolicyCommand returns the commands about the triage policy in force.
func newTriagePolicyCommand(o *options) *cobra.Command {
	command := &cobra.Command{
		Use:   "triage-policy",
		Short: "Show the stored triage policies and put one in force",
		Long: "Show the stored triage policies and put one in force.\n\n" +
			"A triage policy says how findings are categorised and when they are due. The one\n" +
			"triage.config.ocm.software describes is only a proposal: findings are assessed\n" +
			"under the policy in force, which is stored in the database and changes only when\n" +
			"another one is activated.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	command.AddCommand(
		&cobra.Command{
			Use:   "list",
			Short: "List the stored triage policies",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return withEnvironment(cmd.Context(), o, func(ctx context.Context, cfg *genericv1.Config, env *server.Environment) error {
					return listTriagePolicies(ctx, cfg, env, cmd.OutOrStdout())
				})
			},
		},
		&cobra.Command{
			Use:   "activate {hash}",
			Short: "Put a stored triage policy in force and assess everything again under it",
			Long: "Put a stored triage policy in force and assess everything again under it.\n\n" +
				"The policy is one that was proposed before, or the one the triage.config.ocm.software\n" +
				"of this command proposes. The command runs until every assessment is made again and\n" +
				"logs how far it is. When it is interrupted, the activation continues where it was:\n" +
				"with the next run of the command, or in a scheduler process.",
			Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return withEnvironment(cmd.Context(), o, func(ctx context.Context, cfg *genericv1.Config, env *server.Environment) error {
					return activateTriagePolicy(ctx, cfg, env, args[0], cmd.OutOrStdout())
				})
			},
		},
	)
	return command
}

// withEnvironment runs fn with the environment of the configuration on the command
// line, on a database whose schema is migrated.
func withEnvironment(ctx context.Context, o *options, fn func(ctx context.Context, cfg *genericv1.Config, env *server.Environment) error) (err error) {
	cfg, err := o.config()
	if err != nil {
		return err
	}
	env, err := server.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, env.Close()) }()
	if err := migrated(ctx, env.Store); err != nil {
		return err
	}
	return fn(ctx, cfg, env)
}

// listTriagePolicies prints the stored triage policies, oldest first, and says which one
// is in force and which one the configuration proposes.
func listTriagePolicies(ctx context.Context, cfg *genericv1.Config, env *server.Environment, out io.Writer) error {
	proposed, err := server.ProposedTriagePolicy(cfg)
	if err != nil {
		return err
	}
	policies, err := env.Store.ListTriagePolicies(ctx)
	if err != nil {
		return err
	}

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "HASH\tCREATED\tACTIVATED\tACTIVE\tPROPOSED"); err != nil {
		return err
	}
	stored := false
	for _, policy := range policies {
		activated := "-"
		if policy.ActivatedAt != nil {
			activated = policy.ActivatedAt.UTC().Format(time.RFC3339)
		}
		stored = stored || policy.Hash == proposed.Hash
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", policy.Hash, policy.CreatedAt.UTC().Format(time.RFC3339),
			activated, yesNo(policy.Active), yesNo(policy.Hash == proposed.Hash)); err != nil {
			return err
		}
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if !stored {
		_, err = fmt.Fprintf(out, "\ntriage.config proposes policy %s, which is not stored yet; \"odg triage-policy activate %s\" stores it and puts it in force\n",
			proposed.Hash, proposed.Hash)
	}
	return err
}

func yesNo(yes bool) string {
	if yes {
		return "yes"
	}
	return "no"
}

// activateTriagePolicy puts the policy with the given hash in force and runs the
// activation in this process until it has finished.
func activateTriagePolicy(ctx context.Context, cfg *genericv1.Config, env *server.Environment, hash string, out io.Writer) error {
	// What the configuration proposes can be activated without a service process
	// having stored it first.
	proposed, err := server.ProposedTriagePolicy(cfg)
	if err != nil {
		return err
	}
	if _, err := env.Store.ProposeTriagePolicy(ctx, proposed); err != nil {
		return err
	}

	operation, err := env.Store.ActivateTriagePolicy(ctx, hash, store.ActorSystem, telemetry.Traceparent(ctx))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("triage policy %s is not stored: it is neither one that was proposed before nor the one triage.config proposes (%s); "+
			"\"odg triage-policy list\" shows the stored ones", hash, proposed.Hash)
	case errors.Is(err, store.ErrOperationActive):
		// An activation that was interrupted is taken up again; one of another policy
		// has to finish first.
		operation, err = activeActivation(ctx, env.Store)
		if err != nil {
			return err
		}
		if operation.Subject != hash {
			return fmt.Errorf("triage policy %s is being activated (operation %d, %s): only one activation runs at a time", operation.Subject, operation.ID, operation.State)
		}
		slog.InfoContext(ctx, "the activation was started before and is continued", "operation", operation.ID, "triage_policy", hash, "processed", operation.Processed)
	case err != nil:
		return err
	default:
		slog.InfoContext(ctx, "triage policy activation created", "operation", operation.ID, "triage_policy", hash, "total", total(operation.Total))
	}

	finished, err := runActivation(ctx, env, operation.ID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "triage policy %s is in force: %d of %s assessments were made again (operation %d)\n",
		hash, finished.Processed, total(finished.Total), finished.ID)
	return err
}

// activeActivation returns the activation that is pending or running.
func activeActivation(ctx context.Context, db *store.Store) (*store.Operation, error) {
	operations, _, err := db.ListOperations(ctx, store.OperationFilter{
		Kinds:  []store.OperationKind{store.OperationTriagePolicyActivation},
		States: []store.OperationState{store.OperationPending, store.OperationRunning},
	}, store.Page{Size: 1})
	if err != nil {
		return nil, err
	}
	if len(operations) == 0 {
		return nil, errors.New("another triage policy activation was running and has just ended: run the command again")
	}
	return &operations[0], nil
}

// runActivation runs the activation operation with the given id in this process until
// it has ended, and returns it. When another process holds it (a scheduler was faster),
// it follows that process and takes over if it dies.
func runActivation(ctx context.Context, env *server.Environment, id int64) (*store.Operation, error) {
	progress := &progress{interval: progressInterval}
	for {
		claimed, err := env.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, env.Owner, activationLease)
		if err != nil {
			return nil, err
		}
		if claimed != nil {
			err := env.Store.RunActivation(ctx, claimed, store.ActivationOptions{Lease: activationLease, Progress: progress.report})
			switch {
			case err == nil, errors.Is(err, store.ErrLeaseLost):
				// Done, or taken over by another process: what became of it says the
				// operation.
			case ctx.Err() != nil:
				return nil, fmt.Errorf("interrupted: the activation continues where it was when this command is run again, or in a scheduler process: %w", err)
			default:
				// The operation is still this process's: it ends as failed, so that it
				// does not block the next activation.
				finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), followInterval)
				finishErr := env.Store.FinishOperation(finishCtx, claimed.ID, env.Owner, store.OperationFailed, err.Error())
				cancel()
				return nil, errors.Join(err, finishErr)
			}
		}

		current, err := env.Store.GetOperation(ctx, id)
		if err != nil {
			return nil, err
		}
		switch current.State {
		case store.OperationSucceeded:
			progress.last = time.Time{}
			progress.report(current.Processed, current.Total)
			return current, nil
		case store.OperationFailed, store.OperationSuperseded:
			return nil, fmt.Errorf("triage policy activation %d ended %s: %s", current.ID, current.State, current.Error)
		case store.OperationPending, store.OperationRunning:
			progress.report(current.Processed, current.Total)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("interrupted: the activation continues in the process that runs it: %w", ctx.Err())
		case <-time.After(followInterval):
		}
	}
}

// progress logs how far an activation is, at most once per interval.
type progress struct {
	interval time.Duration
	last     time.Time
}

func (p *progress) report(processed int64, of *int64) {
	if !p.last.IsZero() && time.Since(p.last) < p.interval {
		return
	}
	p.last = time.Now()
	slog.Info("triage policy activation", "processed", processed, "total", total(of))
}

// total renders the number of assessments an activation was created with.
func total(of *int64) string {
	if of == nil {
		return "unknown"
	}
	return fmt.Sprint(*of)
}
