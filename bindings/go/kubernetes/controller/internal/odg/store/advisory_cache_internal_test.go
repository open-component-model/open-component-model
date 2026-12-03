package store

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keepRead puts advisories into a cache as a read of them does.
func keepRead(c *advisoryCache, advisories map[int64]string, ids ...int64) {
	read := make(map[int64][]byte, len(advisories))
	for id, data := range advisories {
		read[id] = []byte(data)
	}
	c.put(read, ids)
}

// lookup asks a cache for advisories and returns what it holds of them, as text, and
// what it lacks.
func lookup(c *advisoryCache, ids ...int64) (map[int64]string, []int64) {
	found := map[int64][]byte{}
	missing := c.get(ids, found)
	out := make(map[int64]string, len(found))
	for id, data := range found {
		out[id] = string(data)
	}
	return out, missing
}

func TestAdvisoryCache(t *testing.T) {
	t.Parallel()

	t.Run("a cold cache holds nothing and says what is to be read", func(t *testing.T) {
		t.Parallel()
		c := newAdvisoryCache(4, 100)
		found, missing := lookup(c, 3, 1, 2)
		assert.Empty(t, found)
		assert.Equal(t, []int64{3, 1, 2}, missing)
		entries, bytes := c.size()
		assert.Zero(t, entries)
		assert.Zero(t, bytes)
	})

	t.Run("what was read is held", func(t *testing.T) {
		t.Parallel()
		c := newAdvisoryCache(4, 100)
		// Only the ids that were asked for are taken from what a read returned.
		keepRead(c, map[int64]string{1: `{"cve":"CVE-1"}`, 2: `{"cve":"CVE-2"}`, 9: `{"cve":"CVE-9"}`}, 1, 2, 7)
		found, missing := lookup(c, 1, 2, 3, 9)
		assert.Equal(t, map[int64]string{1: `{"cve":"CVE-1"}`, 2: `{"cve":"CVE-2"}`}, found)
		assert.Equal(t, []int64{3, 9}, missing)
		entries, bytes := c.size()
		assert.Equal(t, 2, entries)
		assert.EqualValues(t, 2*len(`{"cve":"CVE-1"}`), bytes)

		// Held once: an advisory that is read again is the one that is held.
		keepRead(c, map[int64]string{1: `{"cve":"another"}`}, 1)
		found, _ = lookup(c, 1)
		assert.JSONEq(t, `{"cve":"CVE-1"}`, found[1], "a row never changes: the entry stays")
		entries, _ = c.size()
		assert.Equal(t, 2, entries)
	})

	t.Run("a full cache drops what was used longest ago, by entries", func(t *testing.T) {
		t.Parallel()
		c := newAdvisoryCache(3, 1000)
		keepRead(c, map[int64]string{1: "a", 2: "b", 3: "c"}, 1, 2, 3)
		// 1 is used, 2 and 3 are not.
		_, missing := lookup(c, 1)
		require.Empty(t, missing)
		keepRead(c, map[int64]string{4: "d", 5: "e"}, 4, 5)
		found, missing := lookup(c, 1, 2, 3, 4, 5)
		assert.Equal(t, map[int64]string{1: "a", 4: "d", 5: "e"}, found)
		assert.Equal(t, []int64{2, 3}, missing)
		entries, bytes := c.size()
		assert.Equal(t, 3, entries)
		assert.EqualValues(t, 3, bytes)
	})

	t.Run("a full cache drops what was used longest ago, by bytes", func(t *testing.T) {
		t.Parallel()
		c := newAdvisoryCache(1000, 10)
		keepRead(c, map[int64]string{1: "aaaa", 2: "bbbb"}, 1, 2)
		entries, bytes := c.size()
		assert.Equal(t, 2, entries)
		assert.EqualValues(t, 8, bytes)
		keepRead(c, map[int64]string{3: "cccc"}, 3)
		found, missing := lookup(c, 1, 2, 3)
		assert.Equal(t, map[int64]string{2: "bbbb", 3: "cccc"}, found)
		assert.Equal(t, []int64{1}, missing)
		_, bytes = c.size()
		assert.EqualValues(t, 8, bytes)

		// An advisory that alone is larger than the cache may be is not held, and
		// nothing is dropped for it.
		keepRead(c, map[int64]string{4: "ddddddddddd"}, 4)
		found, missing = lookup(c, 2, 3, 4)
		assert.Len(t, found, 2)
		assert.Equal(t, []int64{4}, missing)
	})

	t.Run("a cache that may hold nothing holds nothing", func(t *testing.T) {
		t.Parallel()
		for _, c := range []*advisoryCache{newAdvisoryCache(0, 1000), newAdvisoryCache(1000, 0)} {
			keepRead(c, map[int64]string{1: "a"}, 1)
			found, missing := lookup(c, 1)
			assert.Empty(t, found)
			assert.Equal(t, []int64{1}, missing)
		}
	})
}

// Readers and writers use a cache that is far too small for what they ask for: every
// answer is the data of the advisory that was asked for, and the bounds hold whenever
// anybody looks.
func TestAdvisoryCacheConcurrentUse(t *testing.T) {
	t.Parallel()
	const (
		maxEntries = 16
		maxBytes   = 96
		advisories = 200
		workers    = 16
		rounds     = 300
	)
	dataOf := func(id int64) string { return `{"n":` + strconv.FormatInt(id, 10) + `}` }
	c := newAdvisoryCache(maxEntries, maxBytes)
	var wg sync.WaitGroup
	failures := make(chan string, workers)
	for worker := range workers {
		wg.Go(func() {
			for round := range rounds {
				ids := make([]int64, 0, 8)
				for i := range 8 {
					ids = append(ids, int64((worker*31+round*7+i*13)%advisories))
				}
				found := map[int64][]byte{}
				missing := c.get(ids, found)
				for id, data := range found {
					if string(data) != dataOf(id) {
						failures <- "advisory " + strconv.FormatInt(id, 10) + " reads as " + string(data)
						return
					}
				}
				read := make(map[int64][]byte, len(missing))
				for _, id := range missing {
					read[id] = []byte(dataOf(id))
				}
				c.put(read, missing)
				if entries, bytes := c.size(); entries > maxEntries || bytes > maxBytes {
					failures <- "the cache holds " + strconv.Itoa(entries) + " advisories of " + strconv.FormatInt(bytes, 10) + " bytes"
					return
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	entries, bytes := c.size()
	assert.Positive(t, entries)
	assert.LessOrEqual(t, entries, maxEntries)
	assert.LessOrEqual(t, bytes, int64(maxBytes))
}

func TestAssembleSharedData(t *testing.T) {
	t.Parallel()
	advisory := []byte(`{"cve": "CVE-1"}`)
	// A finding that is all advisory reads as the advisory, and holds a copy of it.
	whole := assembleSharedData([]byte(`{}`), advisory)
	assert.JSONEq(t, `{"cve": "CVE-1"}`, string(whole))
	whole[2] = 'X'
	assert.JSONEq(t, `{"cve": "CVE-1"}`, string(advisory), "the shared data is not what was handed out")

	joined := assembleSharedData([]byte(`{"package_name": "zlib"}`), advisory)
	assert.JSONEq(t, `{"package_name": "zlib", "cve": "CVE-1"}`, string(joined))
	assert.JSONEq(t, `{"package_name": "zlib"}`, string(assembleSharedData([]byte(`{"package_name": "zlib"}`), nil)))
	assert.Equal(t, `{}`, string(assembleSharedData([]byte(`{}`), []byte(`{}`))))
}
