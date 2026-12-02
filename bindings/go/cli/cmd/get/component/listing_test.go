package component

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderNames_Formats(t *testing.T) {
	names := []string{"ocm.software/a", "ocm.software/b"}
	for _, format := range []string{"table", "json", "yaml", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			var buf strings.Builder
			require.NoError(t, renderNames(&buf, format, names))
			out := buf.String()
			assert.Contains(t, out, "ocm.software/a")
			assert.Contains(t, out, "ocm.software/b")
			switch format {
			case "table":
				// A single COMPONENT column, no VERSION column.
				assert.Contains(t, strings.ToUpper(out), "COMPONENT")
				assert.NotContains(t, strings.ToUpper(out), "VERSION")
			default:
				// The structured shape is a list of component objects.
				assert.Contains(t, out, "component")
			}
		})
	}
}

func TestRenderNames_JSONShape(t *testing.T) {
	var buf strings.Builder
	require.NoError(t, renderNames(&buf, "json", []string{"ocm.software/a"}))
	assert.JSONEq(t, `[{"component":"ocm.software/a"}]`, buf.String())
}

// An empty result must encode as an empty list, not null, so `-o json | jq '.[]'`
// works.
func TestRenderNames_EmptyIsEmptyList(t *testing.T) {
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			var buf strings.Builder
			require.NoError(t, renderNames(&buf, format, nil))
			assert.Equal(t, "[]", strings.TrimSpace(buf.String()))
		})
	}
}

// The table of an empty result has the header but no rows.
func TestRenderNames_EmptyTable(t *testing.T) {
	var buf strings.Builder
	require.NoError(t, renderNames(&buf, "table", nil))
	out := buf.String()
	assert.Contains(t, strings.ToUpper(out), "COMPONENT")
	assert.NotContains(t, out, "ocm.software")
}
