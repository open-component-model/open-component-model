package list

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/dag"
)

func TestSerializer_EmptyList(t *testing.T) {
	tests := []struct {
		format render.OutputFormat
		want   string
	}{
		{render.OutputFormatJSON, "[]\n"},
		{render.OutputFormatYAML, "[]\n"},
		{render.OutputFormatNDJSON, ""},
	}
	for _, tt := range tests {
		t.Run(tt.format.String(), func(t *testing.T) {
			buf := &bytes.Buffer{}
			s := NewSerializer(WithOutputFormat[string](tt.format))
			require.NoError(t, s.Serialize(buf, []*dag.Vertex[string]{}))
			require.Equal(t, tt.want, buf.String())
		})
	}
}
