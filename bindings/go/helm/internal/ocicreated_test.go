package internal_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/helm/internal"
	v1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
)

func TestFormatOCICreated(t *testing.T) {
	r := require.New(t)

	created := time.Date(2026, 11, 30, 23, 15, 4, 700_000_000, time.FixedZone("CET", 3600))
	value := internal.FormatOCICreated(created)
	r.Equal(`"2026-11-30T22:15:04Z"`, string(value))

	parsed, err := v1.ParseOCICreated(value)
	r.NoError(err)
	r.True(parsed.Equal(created.Truncate(time.Second)), "got %s", parsed)
	r.Equal(time.UTC, parsed.Location())
}
