package store

import (
	"container/list"
	"context"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"
)

// What the cache of advisories of one store holds at most. Both bounds hold at once:
// the advisory used longest ago is dropped when either is exceeded.
const (
	// AdvisoryCacheEntries is the number of advisories.
	AdvisoryCacheEntries = 65536
	// AdvisoryCacheBytes is the size of their data together. An advisory of a real
	// scanner is 1.5 to 5 kB, so the bound is reached at roughly 15 000 to 40 000
	// advisories, before the bound of the entries; that one keeps the bookkeeping (about
	// 150 bytes an entry) below 10 MiB when a source reports short advisories.
	AdvisoryCacheBytes = 64 << 20
)

// advisoryCache holds the data of advisories by the id of their row, for the lists
// that read a page of findings at a time (Queries.ListAssessments,
// Queries.ListAssessmentsAsOf): a page of 500 findings names 500 advisories, mostly the
// same ones as the page before and as the page of the next caller, and their data is
// three quarters of what the database would send for the page.
//
// It can be kept without ever being told of a change because there is none: a row of
// advisories is addressed by its content, written once, never changed and never
// deleted, and the id of a row is never given to another one. An entry is therefore
// right for as long as it is held, in every process, and a row that is not held is read
// by its id. What a finding references can change (its next report may name another
// advisory); that is the finding's row, which every list reads from the database.
//
// It is bounded by entries and by bytes (AdvisoryCacheEntries, AdvisoryCacheBytes): a
// store holds at most that much advisory data beside what its callers hold, and drops
// the advisory used longest ago first. It is safe for concurrent use.
type advisoryCache struct {
	maxEntries int
	maxBytes   int64

	mu      sync.Mutex
	bytes   int64
	entries map[int64]*list.Element
	// used orders the entries by their last use, the latest first.
	used *list.List
}

// cachedAdvisory is an entry of the cache. Its data is shared by everybody who was
// handed it and is never written.
type cachedAdvisory struct {
	id   int64
	data []byte
}

func newAdvisoryCache(maxEntries int, maxBytes int64) *advisoryCache {
	return &advisoryCache{maxEntries: maxEntries, maxBytes: maxBytes, entries: map[int64]*list.Element{}, used: list.New()}
}

// get puts the data of the advisories it holds into found and returns the ids it does
// not hold.
func (c *advisoryCache) get(ids []int64, found map[int64][]byte) (missing []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		element, held := c.entries[id]
		if !held {
			missing = append(missing, id)
			continue
		}
		c.used.MoveToFront(element)
		found[id] = element.Value.(*cachedAdvisory).data
	}
	return missing
}

// put holds the data of advisories that were read. An advisory that alone is larger
// than the cache may be is not held.
func (c *advisoryCache) put(read map[int64][]byte, ids []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		data, ok := read[id]
		if _, held := c.entries[id]; !ok || held || int64(len(data)) > c.maxBytes {
			continue
		}
		c.entries[id] = c.used.PushFront(&cachedAdvisory{id: id, data: data})
		c.bytes += int64(len(data))
	}
	for len(c.entries) > c.maxEntries || c.bytes > c.maxBytes {
		oldest := c.used.Back()
		entry := c.used.Remove(oldest).(*cachedAdvisory)
		delete(c.entries, entry.id)
		c.bytes -= int64(len(entry.data))
	}
}

// size returns how many advisories the cache holds and how large their data is.
func (c *advisoryCache) size() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.bytes
}

// cachesAdvisories reports whether the methods of q read advisories through the cache
// of the store: on the pool, and in a transaction that only reads (Store.Snapshot). A
// transaction that writes does not: it can have stored an advisory itself, and a row
// that is not committed is nothing a cache shared with everybody may hold, since the
// transaction can still be rolled back. Such a transaction reads the rows it needs, its
// own included, from the database.
func (q Queries) cachesAdvisories() bool {
	return q.advisories != nil && (!q.tx || q.readOnly)
}

// advisoryData returns the data of the advisories with the given row ids, as PostgreSQL
// writes it. The slices are shared with the cache and must not be written.
//
// What the cache does not hold is read by one statement, on what q runs on: in the
// transaction of the caller, and so in its snapshot, when there is one. On the pool it
// is a statement after the one that returned the ids; it finds every row that one
// referenced, because a row is committed before a finding that references it can be
// seen, and stays as it is from then on. An id without a row is an error: a finding
// never references an advisory that is not stored.
func (q Queries) advisoryData(ctx context.Context, ids []int64) (map[int64][]byte, error) {
	found := make(map[int64][]byte, len(ids))
	if len(ids) == 0 {
		return found, nil
	}
	missing := ids
	if q.cachesAdvisories() {
		missing = q.advisories.get(ids, found)
	}
	if len(missing) == 0 {
		return found, nil
	}
	rows, err := q.db.Query(ctx, `SELECT fa.id, fa.data FROM advisories fa WHERE fa.id = ANY($1::bigint[])`, missing)
	if err != nil {
		return nil, fmt.Errorf("reading advisories: %w", err)
	}
	var (
		id   int64
		data []byte
	)
	if _, err := pgx.ForEachRow(rows, []any{&id, &data}, func() error {
		// Every row is scanned into a slice of its own.
		found[id], data = data, nil
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading advisories: %w", err)
	}
	for _, id := range missing {
		if _, ok := found[id]; !ok {
			return nil, fmt.Errorf("reading advisories: advisory %d, which a finding references, is not stored", id)
		}
	}
	if q.cachesAdvisories() {
		q.advisories.put(found, missing)
	}
	return found, nil
}
