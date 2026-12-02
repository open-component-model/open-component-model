package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

// ErrTriagePolicyCorrupt is matched by the error of every read of a stored triage policy
// whose content does not give the hash it is stored under. Such a policy is never used:
// what it decides is not what was activated.
var ErrTriagePolicyCorrupt = errors.New("the stored triage policy does not match its hash")

// TriagePolicy describes a stored triage policy.
type TriagePolicy struct {
	// Hash identifies the policy (triage.Policy.Hash).
	Hash      string
	CreatedAt time.Time
	// ActivatedAt is when the policy was put in force last, nil when it never was.
	ActivatedAt *time.Time
	// Active says that the policy is the one in force.
	Active bool
}

// policyCache holds the triage policies a store has read, by hash. A policy is what its
// hash says, so an entry never goes stale.
type policyCache struct {
	mu       sync.RWMutex
	policies map[string]triage.Policy
}

func (c *policyCache) load(hash string) (triage.Policy, bool) {
	if c == nil {
		return triage.Policy{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	policy, ok := c.policies[hash]
	return policy, ok
}

func (c *policyCache) store(policy triage.Policy) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.policies == nil {
		c.policies = make(map[string]triage.Policy)
	}
	c.policies[policy.Hash] = policy
}

// activeTriagePolicy is the value of the setting SettingActiveTriagePolicy.
type activeTriagePolicy struct {
	Hash string `json:"hash"`
}

// ProposeTriagePolicy stores a triage policy under its hash unless it is stored already
// and reports whether it was new. Proposing changes nothing about which policy is in
// force; that is ActivateTriagePolicy.
func (q Queries) ProposeTriagePolicy(ctx context.Context, p triage.Policy) (created bool, err error) {
	document, err := p.JSON()
	if err != nil {
		return false, fmt.Errorf("proposing a triage policy: %w", err)
	}
	// What is stored is what is read back: the hash is the one of the document.
	parsed, err := triage.ParsePolicy(document)
	if err != nil {
		return false, fmt.Errorf("proposing a triage policy: %w", err)
	}
	if p.Hash != "" && p.Hash != parsed.Hash {
		return false, fmt.Errorf("proposing a triage policy: its hash %s is not the hash %s of its content", p.Hash, parsed.Hash)
	}
	tag, err := q.db.Exec(ctx, `INSERT INTO triage_policies (hash, config) VALUES ($1, $2) ON CONFLICT (hash) DO NOTHING`,
		parsed.Hash, document)
	if err != nil {
		return false, fmt.Errorf("proposing triage policy %s: %w", parsed.Hash, err)
	}
	return tag.RowsAffected() == 1, nil
}

// GetTriagePolicy returns the stored triage policy with the given hash: ErrNotFound when
// there is none, an error matching ErrTriagePolicyCorrupt when what is stored does not
// give that hash.
func (q Queries) GetTriagePolicy(ctx context.Context, hash string) (triage.Policy, error) {
	if cached, ok := q.policies.load(hash); ok {
		return cached, nil
	}
	var document []byte
	err := q.db.QueryRow(ctx, `SELECT config FROM triage_policies WHERE hash = $1`, hash).Scan(&document)
	if errors.Is(err, pgx.ErrNoRows) {
		return triage.Policy{}, ErrNotFound
	}
	if err != nil {
		return triage.Policy{}, fmt.Errorf("reading triage policy %s: %w", hash, err)
	}
	policy, err := triage.ParsePolicy(document)
	if err != nil {
		return triage.Policy{}, fmt.Errorf("triage policy %s: %w: %w", hash, ErrTriagePolicyCorrupt, err)
	}
	if policy.Hash != hash {
		return triage.Policy{}, fmt.Errorf("triage policy %s: %w: its content has the hash %s", hash, ErrTriagePolicyCorrupt, policy.Hash)
	}
	q.policies.store(policy)
	return policy, nil
}

// activeTriagePolicyHash returns the hash of the policy in force, empty when none is.
func (q Queries) activeTriagePolicyHash(ctx context.Context) (string, error) {
	value, ok, err := q.GetSetting(ctx, SettingActiveTriagePolicy)
	if err != nil || !ok {
		return "", err
	}
	var active activeTriagePolicy
	if err := json.Unmarshal(value, &active); err != nil {
		return "", fmt.Errorf("setting %q: %w", SettingActiveTriagePolicy, err)
	}
	return active.Hash, nil
}

// ActiveTriagePolicy returns the triage policy in force: the one every assessment is
// made under. ErrNotFound when none was activated yet.
func (q Queries) ActiveTriagePolicy(ctx context.Context) (triage.Policy, error) {
	hash, err := q.activeTriagePolicyHash(ctx)
	if err != nil {
		return triage.Policy{}, err
	}
	if hash == "" {
		return triage.Policy{}, ErrNotFound
	}
	policy, err := q.GetTriagePolicy(ctx, hash)
	if errors.Is(err, ErrNotFound) {
		return triage.Policy{}, fmt.Errorf("the active triage policy %s is not stored", hash)
	}
	return policy, err
}

// ListTriagePolicies returns every stored triage policy, oldest first.
func (q Queries) ListTriagePolicies(ctx context.Context) ([]TriagePolicy, error) {
	rows, err := q.db.Query(ctx, `
		SELECT p.hash, p.created_at, p.activated_at,
		       p.hash = COALESCE((SELECT value->>'hash' FROM settings WHERE key = $1), '')
		FROM triage_policies p ORDER BY p.created_at, p.hash`, SettingActiveTriagePolicy)
	policies, err := collect(rows, err, func(row pgx.Row) (TriagePolicy, error) {
		var p TriagePolicy
		err := row.Scan(&p.Hash, &p.CreatedAt, &p.ActivatedAt, &p.Active)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("listing triage policies: %w", err)
	}
	return policies, nil
}

// ActivateTriagePolicy asks for the stored policy with the given hash to be put in
// force: it creates the triage policy activation operation and nothing else. The work
// is RunActivation, by whoever claims the operation (ClaimOperation).
//
// ErrNotFound when no such policy is stored, an error matching ErrTriagePolicyCorrupt
// when it is not what its hash says, ErrOperationActive while another activation is
// pending or running. Activating the policy that is in force already is allowed: it
// assesses everything again.
func (q Queries) ActivateTriagePolicy(ctx context.Context, hash, actor, traceparent string) (*Operation, error) {
	var operation *Operation
	err := q.atomic(ctx, func(q Queries) error {
		var stored bool
		if err := q.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM triage_policies WHERE hash = $1)`, hash).Scan(&stored); err != nil {
			return err
		}
		if !stored {
			return ErrNotFound
		}
		if _, err := q.GetTriagePolicy(ctx, hash); err != nil {
			return err
		}
		total, err := q.countPairs(ctx)
		if err != nil {
			return err
		}
		operation, err = q.CreateOperation(ctx, NewOperation{
			Kind: OperationTriagePolicyActivation, Subject: hash, Total: &total, Actor: actor, Traceparent: traceparent,
		})
		return err
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, ErrNotFound
	case errors.Is(err, ErrOperationActive):
		return nil, ErrOperationActive
	case err != nil:
		return nil, fmt.Errorf("activating triage policy %s: %w", hash, err)
	}
	return operation, nil
}

// ActivationOptions configures RunActivation.
type ActivationOptions struct {
	// Lease is how long the operation stays the runner's after each batch; the default
	// is two minutes. A runner that dies is replaced once it has passed.
	Lease time.Duration
	// Progress, when set, is called after every committed batch with the number of
	// pairs processed so far and the total the operation was created with.
	Progress func(processed int64, total *int64)
}

// activationCursor is the cursor of a triage policy activation.
type activationCursor struct {
	// Flipped says that the policy is in force.
	Flipped bool `json:"flipped"`
	// ResourceID and FindingID are the last pair that was assessed (ReassessAll).
	ResourceID int64 `json:"resource_id"`
	FindingID  int64 `json:"finding_id"`
}

// RunActivation runs a triage policy activation that was claimed with ClaimOperation,
// until it has finished or ctx ends.
//
// Its first transaction puts the policy in force: it sets the activation time and the
// setting SettingActiveTriagePolicy and writes the triage_policy.activated event. Then
// it works in batches of ReassessBatchSize pairs of a usage and a finding, one
// transaction each: a batch assesses its pairs under the policy, writes an
// assessment.changed event with cause "policy" for each one that changed, and records
// the position after it in the operation, in the same transaction. A run that resumes
// an operation, after the process that ran it died or was stopped, therefore continues
// behind the last batch that was committed: nothing is assessed twice and nothing is
// left out. The last batch finishes the operation as succeeded.
//
// While it runs, assessments carry the hash of the old or of the new policy; new scans
// are assessed under the new one from the first transaction on.
//
// An error leaves the operation running: when ctx ended, for whoever claims it next,
// otherwise for the caller to finish as failed (FinishOperation). ErrLeaseLost means
// the operation is no longer the caller's.
func (s *Store) RunActivation(ctx context.Context, op *Operation, o ActivationOptions) error {
	if op == nil || op.Kind != OperationTriagePolicyActivation {
		return errors.New("running a triage policy activation: the operation is not one")
	}
	if o.Lease <= 0 {
		o.Lease = 2 * time.Minute
	}
	policy, err := s.GetTriagePolicy(ctx, op.Subject)
	if err != nil {
		return fmt.Errorf("activating triage policy %s: %w", op.Subject, err)
	}
	var cursor activationCursor
	if err := json.Unmarshal(jsonOr(op.Cursor, "{}"), &cursor); err != nil {
		return fmt.Errorf("activating triage policy %s: cursor of operation %d: %w", op.Subject, op.ID, err)
	}
	processed := op.Processed

	if !cursor.Flipped {
		// A transaction of its own: it holds the triage lock exclusively, and one that
		// does must not go on to lock artifacts, as the batches do.
		cursor.Flipped = true
		position, err := json.Marshal(cursor, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		err = s.InTx(ctx, func(tx *Tx) error {
			if err := tx.putInForce(ctx, policy.Hash, op.Actor); err != nil {
				return err
			}
			return tx.AdvanceOperation(ctx, op.ID, op.LeaseOwner, OperationProgress{Cursor: position, Processed: processed}, o.Lease)
		})
		if errors.Is(err, ErrLeaseLost) {
			return ErrLeaseLost
		}
		if err != nil {
			return fmt.Errorf("activating triage policy %s: %w", op.Subject, err)
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done := false
		next := cursor
		batch := int64(0)
		err := s.InTx(ctx, func(tx *Tx) error {
			last, result, err := tx.ReassessAll(ctx, Pair{ResourceID: cursor.ResourceID, FindingID: cursor.FindingID},
				ReassessBatchSize, AssessPolicy, op.Actor)
			if err != nil {
				return err
			}
			if result.TriagePolicy != policy.Hash {
				return fmt.Errorf("policy %s is in force instead", result.TriagePolicy)
			}
			next = activationCursor{Flipped: true, ResourceID: last.ResourceID, FindingID: last.FindingID}
			batch = result.Pairs
			done = result.Pairs < ReassessBatchSize
			position, err := json.Marshal(next, ocmruntime.JSONOptions)
			if err != nil {
				return err
			}
			if err := tx.AdvanceOperation(ctx, op.ID, op.LeaseOwner, OperationProgress{Cursor: position, Processed: processed + batch}, o.Lease); err != nil {
				return err
			}
			if done {
				return tx.FinishOperation(ctx, op.ID, op.LeaseOwner, OperationSucceeded, "")
			}
			return nil
		})
		if errors.Is(err, ErrLeaseLost) {
			return ErrLeaseLost
		}
		if err != nil {
			return fmt.Errorf("activating triage policy %s: %w", op.Subject, err)
		}
		cursor = next
		processed += batch
		if o.Progress != nil {
			o.Progress(processed, op.Total)
		}
		if done {
			return nil
		}
	}
}

// putInForce makes the stored policy with the given hash the one in force. It waits for
// every transaction that is assessing under the policy before, so that none of them
// commits an assessment under it afterwards.
//
// A policy that writes decisions back to sources finds states that are pending for
// them from the time an earlier policy wrote to them: those are queued to be written
// again. What each source is to hold under this policy is worked out when the pairs
// are assessed under it.
func (q Queries) putInForce(ctx context.Context, hash, actor string) error {
	if err := q.lockTriage(ctx, true); err != nil {
		return err
	}
	previous, err := q.activeTriagePolicyHash(ctx)
	if err != nil {
		return err
	}
	tag, err := q.db.Exec(ctx, `UPDATE triage_policies SET activated_at = now() WHERE hash = $1`, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("triage policy %s is not stored", hash)
	}
	if previous == hash {
		return nil
	}
	value, err := json.Marshal(activeTriagePolicy{Hash: hash}, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	if err := q.PutSetting(ctx, SettingActiveTriagePolicy, value); err != nil {
		return err
	}
	policy, err := q.GetTriagePolicy(ctx, hash)
	if err != nil {
		return err
	}
	if sources := writebackSources(policy); len(sources) > 0 {
		if err := q.lockWriteback(ctx, false); err != nil {
			return err
		}
		if err := q.enqueuePendingWritebacks(ctx, sources); err != nil {
			return err
		}
	}
	data, err := json.Marshal(map[string]string{"hash": hash, "previous": previous}, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	return q.AppendEvent(ctx, Event{Kind: EventTriagePolicyActivated, Actor: actor, Data: data})
}

// ensureInterval is how often EnsureTriagePolicy looks again while another process
// activates the first policy.
const ensureInterval = 250 * time.Millisecond

// EnsureTriagePolicy is what a process does with the policy its configuration proposes
// when it starts: it stores the policy (ProposeTriagePolicy) and, when no policy is in
// force yet, activates it and runs the activation here, as owner. It returns the policy
// in force afterwards, which is another one than proposed when one was in force
// already: a changed proposal is only ever activated on request.
//
// Several processes starting on an empty database agree on one policy: one runs the
// activation, the others wait for it.
func (s *Store) EnsureTriagePolicy(ctx context.Context, proposed triage.Policy, owner string) (triage.Policy, error) {
	if proposed.Hash == "" {
		return triage.Policy{}, errors.New("the proposed triage policy has no hash: make it with triage.NewPolicy")
	}
	if _, err := s.ProposeTriagePolicy(ctx, proposed); err != nil {
		return triage.Policy{}, err
	}
	for {
		active, err := s.ActiveTriagePolicy(ctx)
		if err == nil {
			return active, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return triage.Policy{}, err
		}
		// Asked for only while no policy is in force, and that under the lock a policy
		// is put in force with: a process that comes late never activates its proposal
		// over the one another process just put in force.
		err = s.InTx(ctx, func(tx *Tx) error {
			if err := tx.lockTriage(ctx, true); err != nil {
				return err
			}
			hash, err := tx.activeTriagePolicyHash(ctx)
			if err != nil || hash != "" {
				return err
			}
			if _, err := tx.ActivateTriagePolicy(ctx, proposed.Hash, ActorSystem, ""); err != nil && !errors.Is(err, ErrOperationActive) {
				return err
			}
			return nil
		})
		if err != nil {
			return triage.Policy{}, err
		}
		operation, err := s.ClaimOperation(ctx, []OperationKind{OperationTriagePolicyActivation}, owner, 2*time.Minute)
		if err != nil {
			return triage.Policy{}, err
		}
		if operation != nil {
			if err := s.RunActivation(ctx, operation, ActivationOptions{}); err != nil {
				return triage.Policy{}, err
			}
			continue
		}
		// Another process runs the activation.
		select {
		case <-ctx.Done():
			return triage.Policy{}, ctx.Err()
		case <-time.After(ensureInterval):
		}
	}
}
