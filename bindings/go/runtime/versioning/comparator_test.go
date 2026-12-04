package versioning_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// failingScheme claims every version and fails every comparison.
type failingScheme struct{ err error }

func (failingScheme) Name() string                          { return "failing" }
func (failingScheme) Matches(string) bool                   { return true }
func (s failingScheme) Compare(string, string) (int, error) { return 0, s.err }
func (failingScheme) Valid(string) bool                     { return true }
func (failingScheme) Satisfies(string, string) (bool, error) {
	return true, nil
}
func (failingScheme) ValidateConstraint(string) error { return nil }

func TestComparator_SortsWithSlicesSortStableFunc(t *testing.T) {
	compare, cmpErr := versioning.Default().Comparator()
	versions := []string{"1.9.0", "1.10.0", "0.1.0"}
	slices.SortStableFunc(versions, compare)
	require.NoError(t, cmpErr())
	assert.Equal(t, []string{"0.1.0", "1.9.0", "1.10.0"}, versions)
}

func TestComparator_KeepsFirstError(t *testing.T) {
	want := errors.New("cannot compare")
	compare, cmpErr := versioning.NewRegistry(failingScheme{err: want}).Comparator()

	assert.Equal(t, 0, compare("a", "b"))
	require.ErrorIs(t, cmpErr(), want)

	// After an error, compare stops calling the scheme and returns 0.
	assert.Equal(t, 0, compare("c", "d"))
	require.ErrorIs(t, cmpErr(), want)
}

func TestSortDescending_ReturnsCompareError(t *testing.T) {
	want := errors.New("cannot compare")
	err := versioning.NewRegistry(failingScheme{err: want}).SortDescending([]string{"a", "b"})
	require.ErrorIs(t, err, want)
}
