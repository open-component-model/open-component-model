package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// maxUnplanned bounds how many policies are remembered as expanded without a scanner.
// It is reached only when a configured scanner never answers while policies come and go
// for a long time; a policy that is not remembered is planned with the scanner at its
// next expansion, as every policy was before.
const maxUnplanned = 100_000

// unplanned remembers the policies this process expanded while a scanner had not
// answered it.
//
// A policy that names no scanners is scanned by every scanner that scans its resources,
// and what a scanner scans is what it declares. A scanner that has not answered this
// process yet (it is still starting: the first download of a vulnerability database
// takes minutes) has declared nothing here, so an expansion leaves it out. Without this
// memory the scanner would get the policy only at the next expansion, an interval
// later; with it, the policy is expanded again when the scanner answers.
//
// It is the memory of one process. A process that ends before the scanner answered
// takes it along, and what it expanded without the scanner waits for the interval.
type unplanned struct {
	mu       sync.Mutex
	policies map[string]unplannedPolicy
}

// unplannedPolicy is a policy as it was expanded: at this generation, without these
// scanners.
type unplannedPolicy struct {
	generation int64
	scanners   []string
}

// unanswered returns the scanners that have not answered this process yet.
func (s *Scheduler) unanswered() []string {
	var names []string
	for _, name := range s.scanners.Names() {
		if !s.answered(name) {
			names = append(names, name)
		}
	}
	return names
}

// answered reports whether the scanner has declared to this process what it scans.
func (s *Scheduler) answered(scanner string) bool {
	status, ok := s.scanners.Status(scanner)
	return ok && status.Known()
}

// expanding is called when an expansion of the policy starts: from here on that
// expansion answers for the policy, and what was remembered about an earlier one is
// dropped.
func (s *Scheduler) expanding(policyID string) {
	s.unplanned.mu.Lock()
	defer s.unplanned.mu.Unlock()
	delete(s.unplanned.policies, policyID)
}

// expandedWithout is called when an expansion of the policy has ended and is recorded.
// missing are the scanners that had not answered when it started. When one of them has
// answered since, the expansion may have left it out, and the policy is due again at
// once; otherwise the policy is remembered until one of them answers.
//
// Whether a scanner has answered is looked at under the lock replan takes after it saw
// the answer: either this call sees the answer, or replan sees what this call remembers.
func (s *Scheduler) expandedWithout(ctx context.Context, policy *store.Policy, missing []string) {
	if len(missing) == 0 {
		return
	}
	s.unplanned.mu.Lock()
	answered := slices.ContainsFunc(missing, s.answered)
	if !answered && len(s.unplanned.policies) < maxUnplanned {
		s.unplanned.policies[policy.ID] = unplannedPolicy{generation: policy.Generation, scanners: missing}
	}
	s.unplanned.mu.Unlock()

	if !answered {
		return
	}
	if err := s.expandAgain(ctx, policy.ID, policy.Generation); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "a policy that was expanded while a scanner was starting could not be made due again; the scanner gets it at its next expansion",
			"policy", policy.ID, "error", err.Error())
	}
}

// replan makes the policies due that were expanded before the scanner answered this
// process. It is called in every round that finds the scanner to have answered; after
// the first there is nothing left to do for it.
func (s *Scheduler) replan(ctx context.Context, scanner string) error {
	s.unplanned.mu.Lock()
	due := make(map[string]unplannedPolicy)
	for id, policy := range s.unplanned.policies {
		if slices.Contains(policy.scanners, scanner) {
			due[id] = policy
			delete(s.unplanned.policies, id)
		}
	}
	s.unplanned.mu.Unlock()
	if len(due) == 0 {
		return nil
	}

	slog.InfoContext(ctx, "a scanner answered for the first time; the policies that were expanded without it are expanded again",
		"scanner", scanner, "policies", len(due))
	var errs []error
	for id, policy := range due {
		if err := s.expandAgain(ctx, id, policy.generation); err != nil {
			errs = append(errs, err)
			// Not made due: it is tried again in the next round.
			s.unplanned.mu.Lock()
			if _, remembered := s.unplanned.policies[id]; !remembered {
				s.unplanned.policies[id] = policy
			}
			s.unplanned.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

// expandAgain makes a policy due at once that was expanded at the given generation. A
// policy that was put again since is due already, and one that was deleted is gone:
// neither is an error.
func (s *Scheduler) expandAgain(ctx context.Context, policyID string, generation int64) error {
	err := s.store.ExtendExpansion(ctx, policyID, generation, 0)
	if errors.Is(err, store.ErrLeaseLost) {
		return nil
	}
	return err
}
