package internal

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReferenceError(t *testing.T) {
	cause := errors.New(`invalid registry "u:S3CR3T@host"`)

	t.Run("reference with credentials omits the cause", func(t *testing.T) {
		err := ReferenceError("invalid helm OCI reference", "oci://u:S3CR3T@host/x:1", cause)
		require.NotContains(t, err.Error(), "S3CR3T")
		require.Contains(t, err.Error(), `"oci://host/x:1"`)
	})

	t.Run("clean reference keeps the cause", func(t *testing.T) {
		err := ReferenceError("invalid helm OCI reference", "oci://host/x:1", cause)
		require.ErrorIs(t, err, cause)
		require.Contains(t, err.Error(), `"oci://host/x:1"`)
	})
}
