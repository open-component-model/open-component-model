package component

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"

	"github.com/jedib0t/go-pretty/v6/table"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// componentNameEntry is one row of the component listing. It is an object, not
// a bare string, so fields can be added later without breaking consumers.
type componentNameEntry struct {
	Component string `json:"component"`
}

// renderNames writes the component names in the requested output format. The
// table has a single COMPONENT column; the structured formats emit a list of
// componentNameEntry objects, with an empty result encoded as [] (not null).
func renderNames(w io.Writer, format string, names []string) error {
	switch format {
	case render.OutputFormatTable.String():
		t := table.NewWriter()
		t.SetOutputMirror(w)
		t.AppendHeader(table.Row{"Component"})
		for _, name := range names {
			t.AppendRow(table.Row{name})
		}
		setListTableStyle(t)
		t.Render()
		return nil
	default:
		entries := make([]componentNameEntry, 0, len(names))
		for _, name := range names {
			entries = append(entries, componentNameEntry{Component: name})
		}
		return writeStructured(w, format, entries)
	}
}

func setListTableStyle(t table.Writer) {
	style := table.StyleLight
	style.Options.DrawBorder = false
	t.SetStyle(style)
}

// writeStructured writes entries as JSON, NDJSON or YAML. It mirrors the
// encoders the graph renderer uses.
func writeStructured(w io.Writer, format string, entries []componentNameEntry) error {
	switch format {
	case render.OutputFormatJSON.String():
		enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
		return json.MarshalEncode(enc, entries, runtime.JSONOptions)
	case render.OutputFormatNDJSON.String():
		return writeNDJSON(w, entries)
	case render.OutputFormatYAML.String():
		data, err := yaml.Marshal(entries)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	default:
		return fmt.Errorf("invalid output format %q", format)
	}
}

// writeNDJSON writes one JSON object per line.
func writeNDJSON(w io.Writer, entries []componentNameEntry) error {
	for _, e := range entries {
		enc := jsontext.NewEncoder(w)
		if err := json.MarshalEncode(enc, e, runtime.JSONOptions); err != nil {
			return err
		}
	}
	return nil
}
