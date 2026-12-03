package store

// Retried returns how many transactions of the store were run again because the
// database had ended them as the victim of a deadlock. Tests of the lock order assert
// that it stays zero: a deadlock that is retried is otherwise invisible.
func (s *Store) Retried() int64 {
	return s.retried.Load()
}

// TxRetries is how often a transaction is run again at most.
const TxRetries = txRetries

// LimitAdvisoryCache empties the cache of advisories of the store and gives it the
// bounds.
func (s *Store) LimitAdvisoryCache(maxEntries int, maxBytes int64) {
	c := s.advisories
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxEntries, c.maxBytes, c.bytes = maxEntries, maxBytes, 0
	clear(c.entries)
	c.used.Init()
}

// AdvisoryCacheSize returns how many advisories the cache of the store holds and how
// large their data is.
func (s *Store) AdvisoryCacheSize() (entries int, bytes int64) {
	return s.advisories.size()
}
