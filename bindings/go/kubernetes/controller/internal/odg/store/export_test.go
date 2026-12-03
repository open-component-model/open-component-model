package store

import "context"

// Retried returns how many transactions of the store were run again because the
// database had ended them as the victim of a deadlock. Tests of the lock order assert
// that it stays zero: a deadlock that is retried is otherwise invisible.
func (s *Store) Retried() int64 {
	return s.retried.Load()
}

// TxRetries is how often a transaction is run again at most.
const TxRetries = txRetries

// ResourcesDigestOf returns the digest SaveSummary reads for a policy.
func (q Queries) ResourcesDigestOf(ctx context.Context, policyID string) ([]byte, error) {
	return q.resourcesDigest(ctx, policyID)
}
