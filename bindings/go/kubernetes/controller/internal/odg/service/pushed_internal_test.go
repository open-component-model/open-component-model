package service

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
)

// What the scanners that only push have findings of is read once and answered from
// then on, until it is forgotten; a read that fails is not kept.
func TestPushedTypes(t *testing.T) {
	t.Parallel()
	var (
		cache  pushedTypes
		reads  int
		stored = map[string][]scan.FindingType{"ci": {scan.FindingTypeVulnerability}}
		failed = errors.New("database is away")
		fail   bool
	)
	read := func() (map[string][]scan.FindingType, error) {
		reads++
		if fail {
			return nil, failed
		}
		return stored, nil
	}

	fail = true
	_, err := cache.get(read)
	require.ErrorIs(t, err, failed)
	fail = false

	for range 3 {
		got, err := cache.get(read)
		require.NoError(t, err)
		assert.Equal(t, stored, got)
	}
	assert.Equal(t, 2, reads, "the failed read and one that is kept")

	stored = map[string][]scan.FindingType{"ci": {"finding/sarif", scan.FindingTypeVulnerability}}
	got, err := cache.get(read)
	require.NoError(t, err)
	assert.Len(t, got["ci"], 1, "what was read is answered while it is not older than PushedTypesAge")

	cache.forget()
	got, err = cache.get(read)
	require.NoError(t, err)
	assert.Equal(t, stored, got, "forgotten, it is read again")
	assert.Equal(t, 3, reads)
}
