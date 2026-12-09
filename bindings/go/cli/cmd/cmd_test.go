package cmd_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	componentversion "ocm.software/open-component-model/bindings/go/cli/cmd/add/component-version"
	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	accessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// setupTestRepositoryWithDescriptorLibrary creates a test repository with the given component versions
func setupTestRepositoryWithDescriptorLibrary(t *testing.T, versions ...*descriptor.Descriptor) (string, error) {
	t.Helper()
	r := require.New(t)
	archivePath := t.TempDir()
	fs, err := filesystem.NewFS(archivePath, os.O_RDWR)
	r.NoError(err, "could not create test filesystem")
	archive := ctf.NewFileSystemCTF(fs)
	helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err, "could not create helper test repository")

	ctx := t.Context()
	for _, desc := range versions {
		r.NoError(helperRepo.AddComponentVersion(ctx, desc), "could not add component version to test repository")
	}

	return archivePath, nil
}

// createTestDescriptor creates a test component descriptor with the given name and version
func createTestDescriptor(name, version string) *descriptor.Descriptor {
	return &descriptor.Descriptor{
		Meta: descriptor.Meta{
			Version: "v2",
		},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    name,
					Version: version,
				},
			},
			Provider: descriptor.Provider{
				Name: "ocm.software",
			},
		},
	}
}

// trimTreeOutput normalizes a rendered tree for comparison in order to make
// expected values in tests easier to read as the column alignment fits
var treeSpaceRun = regexp.MustCompile(` +`)

// normalizeTreeOutput collapses runs of spaces to one and trims each line, so a
// tree assertion does not depend on the column widths (which the repository row
// label can widen). Only tree output may be passed here, because collapsing
// spaces would corrupt YAML or boxed table output.
func normalizeTreeOutput(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(treeSpaceRun.ReplaceAllString(line, " "))
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// assertRenderedOutput compares rendered get-cv output. Tree and widetree output
// (recognised by the NESTING header) now heads the component rows with a
// repository row that names the source and its type, so the versions are drawn
// under it instead of as orphan roots. The assertion checks that row is present
// and then drops it, because its label embeds the volatile repository path and
// widens the columns; the remaining rows are compared with spaces collapsed.
// Other formats are compared verbatim after trimming surrounding whitespace.
func assertRenderedOutput(t *testing.T, expected, actual, archivePath string) {
	t.Helper()
	if !strings.Contains(actual, "NESTING") {
		require.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(actual), "expected output")
		return
	}

	var repoRow string
	kept := make([]string, 0)
	for _, line := range strings.Split(actual, "\n") {
		if strings.Contains(line, archivePath) {
			repoRow = line
			continue
		}
		kept = append(kept, line)
	}
	require.NotEmpty(t, repoRow, "tree output must include a repository row")
	// The row shows the location and type without the "<type>::" prefix, matching
	// the row of a repository reference.
	require.Equal(t, archivePath+" (CommonTransportFormat)", strings.TrimSpace(repoRow), "repository row")
	require.NotContains(t, repoRow, "::", "repository row must not include the type prefix")

	require.Equal(t, normalizeTreeOutput(expected), normalizeTreeOutput(strings.Join(kept, "\n")), "expected output")
}

// Test_Get_Component_Version_Formats tests the different output formats for the get cv command
func Test_Get_Component_Version_Formats(t *testing.T) {
	// Setup test repository with a single component version
	desc := createTestDescriptor("ocm.software/test-component", "0.0.1")
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, desc)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: desc.Component.Name,
		Version:   desc.Component.Version,
	}
	path := ref.String()

	tests := []struct {
		name           string
		args           []string
		expectedOutput string
		expectedError  bool
	}{
		{
			name: "Default Options (Tree)",
			args: []string{"get", "cv", path},
			expectedOutput: `NESTING  COMPONENT                    VERSION  PROVIDER      IDENTITY                                       
 └─       ocm.software/test-component  0.0.1    ocm.software  name=ocm.software/test-component,version=0.0.1`,
			expectedError: false,
		},
		{
			name: "YAML output",
			args: []string{"get", "cv", path, "--output=yaml"},
			expectedOutput: `
- component:
    componentReferences: null
    name: ocm.software/test-component
    provider: ocm.software
    repositoryContexts: null
    resources: null
    sources: null
    version: 0.0.1
  meta:
    schemaVersion: v2
`,
			expectedError: false,
		},
		{
			name:           "JSON output",
			args:           []string{"get", "cv", path, "--output=json"},
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:           "NDJSON output",
			args:           []string{"get", "cv", path, "--output=ndjson"},
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:           "table output",
			args:           []string{"get", "cv", path, "--output=table"},
			expectedOutput: "COMPONENT                   │ VERSION \n─────────────────────────────┼─────────\n ocm.software/test-component │ 0.0.1",
			expectedError:  false,
		},
		{
			name:           "Invalid output format",
			args:           []string{"get", "cv", path, "--output=invalid"},
			expectedOutput: "",
			expectedError:  true,
		},
		{
			name:           "Non-existent component",
			args:           []string{"get", "cv", "non-existent"},
			expectedOutput: "",
			expectedError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err = test.OCM(t, test.WithArgs(tt.args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			if tt.args[len(tt.args)-1] == "--output=json" || tt.args[len(tt.args)-1] == "--output=ndjson" {
				// Handle JSON output separately
				var resultJSON any
				decoder := jsontext.NewDecoder(result)
				r.NoError(json.UnmarshalDecode(decoder, &resultJSON), "failed to decode result JSON")

				component := map[string]any{
					"component": map[string]any{
						"componentReferences": nil,
						"name":                "ocm.software/test-component",
						"provider":            "ocm.software",
						"repositoryContexts":  nil,
						"resources":           nil,
						"sources":             nil,
						"version":             "0.0.1",
					},
					"meta": map[string]any{
						"schemaVersion": "v2",
					},
				}

				switch {
				case slices.Contains(tt.args, "--output=json"):
					r.EqualValues([]any{component}, resultJSON)
				case slices.Contains(tt.args, "--output=ndjson"):
					r.EqualValues(component, resultJSON)
				}
			}

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			assertRenderedOutput(t, tt.expectedOutput, result.String(), archivePath)
		})
	}
}

// Test_Get_Component_Version_WideTree tests the `-o widetree` output format,
func Test_Get_Component_Version_WideTree(t *testing.T) {
	leaf := createTestDescriptor("ocm.software/leaf", "0.0.1")
	// Two resources sharing a name, distinguished only by their extra identity.
	leaf.Component.Resources = []descriptor.Resource{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta:    descriptor.ObjectMeta{Name: "umc-server", Version: "3.0"},
				ExtraIdentity: runtime.Identity{"variant": "legacy"},
			},
			Type:     "ociImage",
			Relation: descriptor.ExternalRelation,
			Access:   &accessv1.OCIImage{ImageReference: "ghcr.io/example/umc-server:3.0"},
		},
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta:    descriptor.ObjectMeta{Name: "umc-server", Version: "0.47.1"},
				ExtraIdentity: runtime.Identity{"variant": "current"},
			},
			Type:     "ociImage",
			Relation: descriptor.ExternalRelation,
			Access:   &accessv1.OCIImage{ImageReference: "ghcr.io/example/umc-server:0.47.1"},
		},
	}

	root := createTestDescriptor("ocm.software/root", "0.0.1")
	root.Component.Resources = []descriptor.Resource{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "blueprint", Version: "0.0.1"},
			},
			Type:     "blueprint",
			Relation: descriptor.LocalRelation,
			Access:   &accessv1.OCIImage{ImageReference: "ghcr.io/example/blueprint:0.0.1"},
		},
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "chart", Version: "1.2.3"},
			},
			Type:     "helmChart",
			Relation: descriptor.ExternalRelation,
			Access:   &accessv1.OCIImage{ImageReference: "ghcr.io/example/chart:1.2.3"},
		},
	}
	root.Component.References = []descriptor.Reference{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "leaf", Version: leaf.Component.Version},
			},
			Component: leaf.Component.Name,
		},
	}

	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, root, leaf)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{FilePath: archivePath},
		Component:  root.Component.Name,
		Version:    root.Component.Version,
	}
	path := ref.String()

	tests := []struct {
		name           string
		args           []string
		expectedOutput string
	}{
		{
			name: "widetree output",
			args: []string{"get", "cv", path, "--output=widetree"},
			expectedOutput: `
 NESTING  COMPONENT          NAME       VERSION  PROVIDER      TYPE       RELATION  IDENTITY
 └─ ●     ocm.software/root             0.0.1    ocm.software                       version=0.0.1
    ├─                       blueprint  0.0.1                  blueprint  local     version=0.0.1
    └─                       chart      1.2.3                  helmChart  external  version=1.2.3
`,
		},
		{
			name: "widetree output recursive",
			args: []string{"get", "cv", path, "--output=widetree", "--recursive=-1"},
			expectedOutput: `
 NESTING   COMPONENT          NAME        VERSION  PROVIDER      TYPE       RELATION  IDENTITY
 └─ ●      ocm.software/root              0.0.1    ocm.software                       version=0.0.1
    ├─                        blueprint   0.0.1                  blueprint  local     version=0.0.1
    ├─                        chart       1.2.3                  helmChart  external  version=1.2.3
    └─ ●   ocm.software/leaf              0.0.1    ocm.software                       version=0.0.1
       ├─                     umc-server  3.0                    ociImage   external  variant=legacy,version=3.0
       └─                     umc-server  0.47.1                 ociImage   external  variant=current,version=0.47.1
`,
		},
		{
			name: "tree output does not render resources",
			args: []string{"get", "cv", path, "--output=tree", "--recursive=-1"},
			expectedOutput: `
 NESTING  COMPONENT          VERSION  PROVIDER      IDENTITY
 └─ ●     ocm.software/root  0.0.1    ocm.software  name=ocm.software/root,version=0.0.1
    └─    ocm.software/leaf  0.0.1    ocm.software  name=ocm.software/leaf,version=0.0.1
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err := test.OCM(t, test.WithArgs(tt.args...), test.WithOutput(result), test.WithErrorOutput(logs))
			r.NoError(err, "failed to run command")

			assertRenderedOutput(t, tt.expectedOutput, result.String(), archivePath)
		})
	}
}

// Test_Get_Component_Version_Invalid_Semver tests the get cv command with invalid semver constraint
func Test_Get_Component_Version_Invalid_Semver(t *testing.T) {
	// Setup test repository with a single component version
	desc := createTestDescriptor("ocm.software/test-component", "0.0.1")
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, desc)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: desc.Component.Name,
	}
	path := ref.String()

	logs := test.NewJSONLogReader()
	result := new(bytes.Buffer)
	_, err = test.OCM(t, test.WithArgs("get", "cv", path, "--constraint", "invalid-constraint"), test.WithOutput(result), test.WithErrorOutput(logs))

	require.ErrorContains(t, err, "invalid-constraint")
	require.Error(t, err, "expected error but got none")
}

// A constraint that matches no version is an empty query result, not an error,
// in every output format and for both a component and a repository reference.
// A pinned version that does not exist is a failed lookup and still fails.
func Test_Get_Component_Version_Constraint_No_Match(t *testing.T) {
	desc := createTestDescriptor("ocm.software/test-component", "0.0.1")
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, desc)
	require.NoError(t, err)

	componentRef := compref.Ref{Repository: &ctfv1.Repository{FilePath: archivePath}, Component: desc.Component.Name}

	references := map[string]string{
		"component":  componentRef.String(),
		"repository": "ctf::" + archivePath,
	}
	for kind, ref := range references {
		for _, output := range []string{"table", "json", "yaml", "ndjson", "tree", "widetree"} {
			t.Run(kind+"/"+output, func(t *testing.T) {
				result := new(bytes.Buffer)
				_, err := test.OCM(t, test.WithArgs("get", "cv", ref, "--constraint", "> 9.0.0", "-o", output), test.WithOutput(result))
				require.NoError(t, err)
				out := result.String()
				switch output {
				case "json":
					assert.JSONEq(t, "[]", out)
				case "yaml":
					assert.Equal(t, "[]", strings.TrimSpace(out))
				case "ndjson":
					assert.Empty(t, strings.TrimSpace(out))
				default:
					assert.NotContains(t, out, desc.Component.Name)
				}
			})
		}
	}

	t.Run("pinned version that does not exist", func(t *testing.T) {
		_, err := test.OCM(t, test.WithArgs("get", "cv", componentRef.String()+":9.9.9", "-o", "json"), test.WithOutput(new(bytes.Buffer)))
		require.Error(t, err)
	})

	// A component with no version at all is not a constraint that matched nothing.
	missingRef := compref.Ref{Repository: &ctfv1.Repository{FilePath: archivePath}, Component: "ocm.software/misspelled"}
	for _, args := range [][]string{
		{"-o", "table"}, {"-o", "json"}, {"-o", "yaml"}, {"-o", "ndjson"}, {"-o", "tree"}, {"--recursive"},
	} {
		t.Run("component without versions/"+strings.Join(args, " "), func(t *testing.T) {
			_, err := test.OCM(t, test.WithArgs(append([]string{"get", "cv", missingRef.String()}, args...)...), test.WithOutput(new(bytes.Buffer)))
			require.ErrorContains(t, err, "no readable component versions")
		})
	}
}

// Test_Get_Component_Version_Formats_Recursive tests the different output formats for the get cv command
func Test_Get_Component_Version_Formats_Recursive(t *testing.T) {
	// Setup test repository
	leafa := createTestDescriptor("ocm.software/leaf-a", "0.0.1")
	leafb := createTestDescriptor("ocm.software/leaf-b", "0.0.1")
	root := createTestDescriptor("ocm.software/root", "0.0.1")
	root.Component.References = []descriptor.Reference{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "leaf-a",
					Version: leafa.Component.Version,
				},
			},
			Component: leafa.Component.Name,
		},
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "leaf-b",
					Version: leafb.Component.Version,
				},
			},
			Component: leafb.Component.Name,
		},
	}

	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, root, leafa, leafb)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: root.Component.Name,
		Version:   root.Component.Version,
	}
	path := ref.String()

	tests := []struct {
		name           string
		args           []string
		expectedOutput string
		expectedError  bool
	}{
		{
			name: "Default Options (Tree)",
			args: []string{"get", "cv", path, "--recursive=-1"},
			expectedOutput: `NESTING  COMPONENT            VERSION  PROVIDER      IDENTITY                               
 └─ ●     ocm.software/root    0.0.1    ocm.software  name=ocm.software/root,version=0.0.1   
    ├─    ocm.software/leaf-a  0.0.1    ocm.software  name=ocm.software/leaf-a,version=0.0.1 
    └─    ocm.software/leaf-b  0.0.1    ocm.software  name=ocm.software/leaf-b,version=0.0.1`,
			expectedError: false,
		},
		{
			name: "YAML output",
			args: []string{"get", "cv", path, "--output=yaml", "--recursive=-1"},
			expectedOutput: `
- component:
    componentReferences:
    - componentName: ocm.software/leaf-a
      name: leaf-a
      version: 0.0.1
    - componentName: ocm.software/leaf-b
      name: leaf-b
      version: 0.0.1
    name: ocm.software/root
    provider: ocm.software
    repositoryContexts: null
    resources: null
    sources: null
    version: 0.0.1
  meta:
    schemaVersion: v2
- component:
    componentReferences: null
    name: ocm.software/leaf-a
    provider: ocm.software
    repositoryContexts: null
    resources: null
    sources: null
    version: 0.0.1
  meta:
    schemaVersion: v2
- component:
    componentReferences: null
    name: ocm.software/leaf-b
    provider: ocm.software
    repositoryContexts: null
    resources: null
    sources: null
    version: 0.0.1
  meta:
    schemaVersion: v2
`,
			expectedError: false,
		},
		{
			name:           "JSON output",
			args:           []string{"get", "cv", path, "--output=json", "--recursive=-1"},
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:           "NDJSON output",
			args:           []string{"get", "cv", path, "--output=ndjson", "--recursive=-1"},
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:           "table output",
			args:           []string{"get", "cv", path, "--output=table", "--recursive=-1"},
			expectedOutput: "COMPONENT           │ VERSION \n─────────────────────┼─────────\n ocm.software/root   │ 0.0.1   \n ocm.software/leaf-a │ 0.0.1   \n ocm.software/leaf-b │ 0.0.1",
			expectedError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err = test.OCM(t, test.WithArgs(tt.args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}
			r.NoError(err, "failed to run command")

			if slices.Contains(tt.args, "--output=json") || slices.Contains(tt.args, "--output=ndjson") {
				// Handle JSON output separately
				expectedRoot := map[string]any{
					"component": map[string]any{
						"componentReferences": []any{
							map[string]any{
								"name":          "leaf-a",
								"version":       "0.0.1",
								"componentName": "ocm.software/leaf-a",
							},
							map[string]any{
								"name":          "leaf-b",
								"version":       "0.0.1",
								"componentName": "ocm.software/leaf-b",
							},
						},
						"name":               "ocm.software/root",
						"provider":           "ocm.software",
						"repositoryContexts": nil,
						"resources":          nil,
						"sources":            nil,
						"version":            "0.0.1",
					},
					"meta": map[string]any{
						"schemaVersion": "v2",
					},
				}
				expectedLeafA := map[string]any{
					"component": map[string]any{
						"componentReferences": nil,
						"name":                "ocm.software/leaf-a",
						"provider":            "ocm.software",
						"repositoryContexts":  nil,
						"resources":           nil,
						"sources":             nil,
						"version":             "0.0.1",
					},
					"meta": map[string]any{
						"schemaVersion": "v2",
					},
				}
				expectedLeafB := map[string]any{
					"component": map[string]any{
						"componentReferences": nil,
						"name":                "ocm.software/leaf-b",
						"provider":            "ocm.software",
						"repositoryContexts":  nil,
						"resources":           nil,
						"sources":             nil,
						"version":             "0.0.1",
					},
					"meta": map[string]any{
						"schemaVersion": "v2",
					},
				}

				var resultJSON any
				decoder := jsontext.NewDecoder(result)
				switch {
				case slices.Contains(tt.args, "--output=json"):
					r.NoError(json.UnmarshalDecode(decoder, &resultJSON), "failed to decode result JSON")
					r.EqualValues([]any{expectedRoot, expectedLeafA, expectedLeafB}, resultJSON)
				case slices.Contains(tt.args, "--output=ndjson"):
					r.NoError(json.UnmarshalDecode(decoder, &resultJSON))
					r.EqualValues(expectedRoot, resultJSON)
					r.NoError(json.UnmarshalDecode(decoder, &resultJSON))
					r.EqualValues(expectedLeafA, resultJSON)
					r.NoError(json.UnmarshalDecode(decoder, &resultJSON))
					r.EqualValues(expectedLeafB, resultJSON)
				}
			}

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			assertRenderedOutput(t, tt.expectedOutput, result.String(), archivePath)
		})
	}
}

// Test_List_Component_Version_Variations tests different variations of listing component versions
func Test_List_Component_Version_Variations(t *testing.T) {
	// Setup test repository with multiple component versions
	desc1 := createTestDescriptor("ocm.software/test-component", "0.0.1")
	desc2 := createTestDescriptor("ocm.software/test-component", "0.0.2")
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, desc1, desc2)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: desc1.Component.Name,
	}

	path := ref.String()

	tests := []struct {
		name           string
		args           []string
		expectedOutput string
		expectedError  bool
	}{
		{
			name:           "Default Options (Table) - all versions",
			args:           []string{"get", "cv", path},
			expectedOutput: "COMPONENT                   │ VERSION \n─────────────────────────────┼─────────\n ocm.software/test-component │ 0.0.2   \n                             │ 0.0.1",
			expectedError:  false,
		},
		{
			name:           "table output - all versions",
			args:           []string{"get", "cv", path, "--output=table"},
			expectedOutput: "COMPONENT                   │ VERSION \n─────────────────────────────┼─────────\n ocm.software/test-component │ 0.0.2   \n                             │ 0.0.1",
			expectedError:  false,
		},
		{
			name:           "Latest version only",
			args:           []string{"get", "cv", path, "--latest"},
			expectedOutput: "COMPONENT                   │ VERSION \n─────────────────────────────┼─────────\n ocm.software/test-component │ 0.0.2",
			expectedError:  false,
		},
		{
			name:          "No versions",
			args:          []string{"get", "cv", "."},
			expectedError: true,
		},
		{
			name:           "Semver constraint",
			args:           []string{"get", "cv", path, "--constraint", "< 0.0.2"},
			expectedOutput: "COMPONENT                   │ VERSION \n─────────────────────────────┼─────────\n ocm.software/test-component │ 0.0.1",
			expectedError:  false,
		},
		{
			name:           "Invalid semver constraint",
			args:           []string{"get", "cv", path, "--constraint", "invalid"},
			expectedOutput: "",
			expectedError:  true,
		},
		{
			name:           "Non-existent component",
			args:           []string{"get", "cv", "non-existent"},
			expectedOutput: "",
			expectedError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err = test.OCM(t, test.WithArgs(tt.args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			assertRenderedOutput(t, tt.expectedOutput, result.String(), archivePath)
		})
	}
}

// Test_List_Component_Version_Variations tests different variations of listing component versions
func Test_List_Component_Version_Variations_Recursive(t *testing.T) {
	// Setup test repository
	leafa := createTestDescriptor("ocm.software/leaf-a", "0.0.1")
	leafb := createTestDescriptor("ocm.software/leaf-b", "0.0.1")
	desc1 := createTestDescriptor("ocm.software/root", "0.0.1")
	desc2 := createTestDescriptor("ocm.software/root", "0.0.2")

	desc1.Component.References = []descriptor.Reference{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "leaf-a",
					Version: leafa.Component.Version,
				},
			},
			Component: leafa.Component.Name,
		},
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "leaf-b",
					Version: leafb.Component.Version,
				},
			},
			Component: leafb.Component.Name,
		},
	}
	desc2.Component.References = []descriptor.Reference{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "leaf-a",
					Version: leafa.Component.Version,
				},
			},
			Component: leafa.Component.Name,
		},
	}
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, desc1, desc2, leafa, leafb)
	require.NoError(t, err)

	ref := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: desc1.Component.Name,
	}

	path := ref.String()

	tests := []struct {
		name           string
		args           []string
		expectedOutput string
		expectedError  bool
	}{
		{
			name:           "table output - all versions",
			args:           []string{"get", "cv", path, "--output=table", "--recursive=-1"},
			expectedOutput: "COMPONENT           │ VERSION \n─────────────────────┼─────────\n ocm.software/root   │ 0.0.2   \n ocm.software/leaf-a │ 0.0.1   \n ocm.software/root   │ 0.0.1   \n ocm.software/leaf-a │ 0.0.1   \n ocm.software/leaf-b │ 0.0.1",
			expectedError:  false,
		},
		{
			name: "Default Options (Tree) - all versions",
			args: []string{"get", "cv", path, "--recursive=-1"},
			expectedOutput: `NESTING  COMPONENT            VERSION  PROVIDER      IDENTITY                               
 ├─ ●     ocm.software/root    0.0.2    ocm.software  name=ocm.software/root,version=0.0.2   
 │  └─    ocm.software/leaf-a  0.0.1    ocm.software  name=ocm.software/leaf-a,version=0.0.1 
 └─ ●     ocm.software/root    0.0.1    ocm.software  name=ocm.software/root,version=0.0.1   
    ├─    ocm.software/leaf-a  0.0.1    ocm.software  name=ocm.software/leaf-a,version=0.0.1 
    └─    ocm.software/leaf-b  0.0.1    ocm.software  name=ocm.software/leaf-b,version=0.0.1`,
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err = test.OCM(t, test.WithArgs(tt.args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			assertRenderedOutput(t, tt.expectedOutput, result.String(), archivePath)
		})
	}
}

// Test_Get_Component_Version_CTF_Dir tests the call to `ocm get cv <ctf_dir>` command.
// The command has to list all component versions contained in the CTF folder.
func Test_Get_Component_Version_CTF_Dir(t *testing.T) {
	roota := createTestDescriptor("ocm.software/root-a", "0.0.1")
	rootb := createTestDescriptor("ocm.software/root-b", "0.0.2")

	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, roota, rootb)
	require.NoError(t, err)

	tests := []struct {
		name          string
		args          []string
		configYAML    string
		expectedError bool
	}{
		{
			name:          "get cv from CTF dir - default",
			args:          []string{"get", "cv", archivePath, "-o", "tree"},
			expectedError: false,
		},
		{
			// The resolver configuration in the configYAML points to a non-existing path.
			// Therefore, the command would fail to find the components when doing rendering,
			// if there were no dynamically added resolvers, that take precedence over the config file.
			name: "get cv from CTF dir - override resolvers from config",
			args: []string{"get", "cv", archivePath, "-o", "tree"},
			configYAML: `
type: generic.config.ocm.software/v1
configurations:
- type: resolvers.config.ocm.software
  resolvers:
  - repository:
      type: CommonTransportFormat/v1
      filePath: /does/not/exist
    componentNamePattern: ocm.software/*`,
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			args := tt.args

			if tt.configYAML != "" {
				tmp := t.TempDir()
				configYAMLFilePath := filepath.Join(tmp, "config-with-resolver.yaml")
				r.NoError(os.WriteFile(configYAMLFilePath, []byte(tt.configYAML), 0o600))
				args = append(args, "--config", configYAMLFilePath)
			}

			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err = test.OCM(t, test.WithArgs(args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			// The repository row (with its type) is the first data row, and the
			// roots are drawn under it in component-name order. The exact column
			// widths depend on the temporary archive path, so assert structure
			// rather than exact text.
			got := strings.TrimSpace(result.String())
			r.Contains(got, "(CommonTransportFormat)", "repository row should show the repository type")
			rootB := strings.Index(got, "ocm.software/root-b")
			rootA := strings.Index(got, "ocm.software/root-a")
			r.GreaterOrEqual(rootB, 0, "root-b should be listed")
			r.GreaterOrEqual(rootA, 0, "root-a should be listed")
			r.Less(rootA, rootB, "root-a should come before root-b in component-name order")
			r.Contains(got, "0.0.2")
			r.Contains(got, "0.0.1")
		})
	}
}

func Test_Add_Component_Version(t *testing.T) {
	r := require.New(t)
	logs := test.NewJSONLogReader()
	tmp := t.TempDir()

	// Create a test file to be added to the component version
	testFilePath := filepath.Join(tmp, "test-file.txt")
	r.NoError(os.WriteFile(testFilePath, []byte("foobar"), 0o600), "could not create test file")

	constructorYAML := fmt.Sprintf(`
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")

	t.Run("base construction", func(t *testing.T) {
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorYAMLFilePath,
			"--repository", archiveFilePath,
		), test.WithErrorOutput(logs))

		r.NoError(err, "could not construct component version")

		entries, err := logs.List()
		r.NoError(err, "failed to list log entries")
		r.NotEmpty(entries, "expected log entries to be present")

		fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
		r.NoError(err, "could not create test filesystem")
		archive := ctf.NewFileSystemCTF(fs)
		helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
		r.NoError(err, "could not create helper test repository")

		desc, err := helperRepo.GetComponentVersion(t.Context(), "ocm.software/examples-01", "1.0.0")
		r.NoError(err, "could not retrieve component version from test repository")

		r.Equal("ocm.software/examples-01", desc.Component.Name, "expected component name to match")
		r.Equal("1.0.0", desc.Component.Version, "expected component version to match")
		r.Len(desc.Component.Resources, 1, "expected one resource in component version")
		r.Equal("my-file", desc.Component.Resources[0].Name, "expected resource name to match")
		r.Equal("blob", desc.Component.Resources[0].Type, "expected resource type to match")
		r.NotNil(desc.Component.Resources[0].Access, "expected resource access to be set")
		r.Equal("LocalBlob/v1", desc.Component.Resources[0].Access.GetType().String(), "expected resource access type to match")

		blb, _, err := helperRepo.GetLocalResource(t.Context(), desc.Component.Name, desc.Component.Version, desc.Component.Resources[0].ToIdentity())
		r.NoError(err, "could not retrieve local resource from test repository")
		var buf bytes.Buffer
		r.NoError(blob.Copy(&buf, blb))
		r.Equal("foobar", buf.String(), "expected resource content to match test file content")

		t.Run("expect failure on invalid semver in constructor", func(t *testing.T) {
			constructorYAML = fmt.Sprintf(`
name: ocm.software/examples-01
version: invalid_1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file-replaced
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

			// Create a replacement test file to be added to the component version
			testFilePath := filepath.Join(tmp, "test-file.txt")
			r.NoError(os.WriteFile(testFilePath, []byte("replaced"), 0o600), "could not create test file")

			constructorYAMLFilePath := filepath.Join(tmp, "component-constructor-replace.yaml")
			r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
			), test.WithErrorOutput(logs), test.WithOutput(result))

			r.Error(err, "expected error on invalid component version semver")
		})

		// The abort policy is deprecated but still honoured until it is removed.
		t.Run("expect failure on existing component version with abort-and-fail", func(t *testing.T) {
			_, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
				"--component-version-conflict-policy", string(componentversion.ComponentVersionConflictPolicyAbortAndFail),
			), test.WithErrorOutput(logs))

			r.Error(err, "expected error on adding existing component version")
			r.Contains(err.Error(), "already exists in target repository", "expected error message about existing component version")

			entries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(entries, "expected log entries to be present")
		})

		t.Run("expect existing component version to be replaced by default", func(t *testing.T) {
			constructorYAML = fmt.Sprintf(`
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file-replaced
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

			// Create a replacement test file to be added to the component version
			testFilePath := filepath.Join(tmp, "test-file.txt")
			r.NoError(os.WriteFile(testFilePath, []byte("replaced"), 0o600), "could not create test file")

			constructorYAMLFilePath := filepath.Join(tmp, "component-constructor-replace.yaml")
			r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
			), test.WithErrorOutput(logs), test.WithOutput(result))

			r.NoError(err, "could not construct component version", "an existing component version is replaced by default")

			entries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(entries, "expected log entries to be present")

			desc, err := helperRepo.GetComponentVersion(t.Context(), "ocm.software/examples-01", "1.0.0")
			r.NoError(err, "could not retrieve component version from test repository")

			r.Equal("ocm.software/examples-01", desc.Component.Name, "expected component name to match")
			r.Equal("1.0.0", desc.Component.Version, "expected component version to match")
			r.Len(desc.Component.Resources, 1, "expected one resource in component version")
			r.Equal("my-file-replaced", desc.Component.Resources[0].Name, "expected resource name to match")

			blb, _, err := helperRepo.GetLocalResource(t.Context(), desc.Component.Name, desc.Component.Version, desc.Component.Resources[0].ToIdentity())
			r.NoError(err, "could not retrieve local resource from test repository")
			var buf bytes.Buffer
			r.NoError(blob.Copy(&buf, blb))
			r.Equal("replaced", buf.String(), "expected resource content to match test file content")
		})

		t.Run("expect failure with working-directory if resources are not in working-directory", func(t *testing.T) {
			r := require.New(t)
			workingDir := filepath.Join(tmp, "working-dir")
			r.NoError(os.Mkdir(workingDir, 0o700), "could not create working directory")

			_, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
				"--working-directory", workingDir,
			), test.WithErrorOutput(logs))

			r.Error(err, "expected error on adding component version with working directory")
		})

		t.Run("base construction with working-directory should not fail if resources are in working-directory", func(t *testing.T) {
			r := require.New(t)
			constructorYAML = fmt.Sprintf(`
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file-replaced
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

			// Create a replacement test file to be added to the component version
			testFilePath := filepath.Join(tmp, "test-file-2.txt")
			r.NoError(os.WriteFile(testFilePath, []byte("replaced"), 0o600), "could not create test file")
			constructorYAMLFilePath := filepath.Join(tmp, "component-constructor-replace-wd.yaml")
			r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

			cmd, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
				"--working-directory", tmp,
			), test.WithErrorOutput(logs))

			r.Equal(new(tmp), ocmctx.FromContext(cmd.Context()).FilesystemConfig().WorkingDirectory, "expected working directory to be set in ocm context automatically")

			r.NoError(err, "could not construct component version with working directory")
		})
	})
	t.Run("construction with references targeting fallback resolvers", func(t *testing.T) {
		r := require.New(t)
		tmp := t.TempDir()
		externalConstructorYAML := `
name: ocm.software/external
version: 1.0.0
provider:
  name: ocm.software
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I come from external!"
`
		externalConstructorYAMLFilePath := filepath.Join(tmp, "component-constructor-external.yaml")
		r.NoError(os.WriteFile(externalConstructorYAMLFilePath, []byte(externalConstructorYAML), 0o600))
		externalArchiveFilePath := filepath.Join(tmp, "transport-archive-external")

		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", externalConstructorYAMLFilePath,
			"--repository", externalArchiveFilePath,
			"--working-directory", tmp,
		), test.WithErrorOutput(logs))
		r.NoError(err, "could not construct component version with working directory")

		legacyResolverConfigYAML := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: ocm.config.ocm.software
  resolvers:
  - repository:
      type: CommonTransportFormat/v1
      filePath: %[1]s
      accessMode: readonly
`, externalArchiveFilePath)

		legacyResolverConfigYAMLFilePath := filepath.Join(tmp, "config-with-legacy-resolver.yaml")
		r.NoError(os.WriteFile(legacyResolverConfigYAMLFilePath, []byte(legacyResolverConfigYAML), 0o600))

		constructorYAML = `
components:
- name: ocm.software/a
  version: 1.0.0
  provider:
    name: ocm.software
  resources:
    - name: my-resource
      type: blob
      input:
        type: utf8/v1
        text: "I come from A"
- name: ocm.software/b
  version: 1.0.0
  provider:
    name: ocm.software
  componentReferences:
    - name: b-to-a # internal reference
      version: 1.0.0
      componentName: ocm.software/a
    - name: external
      version: 1.0.0
      componentName: ocm.software/external # from external repository
  resources:
    - name: my-resource
      type: blob
      input:
        type: utf8/v1
        text: "I come from B"
`

		// Create a replacement test file to be added to the component version
		constructorYAMLFilePath := filepath.Join(tmp, "component-constructor-external-reference.yaml")
		r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

		cmd, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorYAMLFilePath,
			"--repository", archiveFilePath,
			"--working-directory", tmp,
			"--config", legacyResolverConfigYAMLFilePath,
			"--external-component-version-copy-policy", string(componentversion.ExternalComponentVersionCopyPolicyCopyOrFail),
		), test.WithErrorOutput(logs))

		r.Equal(new(tmp), ocmctx.FromContext(cmd.Context()).FilesystemConfig().WorkingDirectory, "expected working directory to be set in ocm context automatically")

		r.NoError(err, "could not construct component version with working directory")

		fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
		r.NoError(err, "could not create test filesystem")
		archive := ctf.NewFileSystemCTF(fs)
		helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
		r.NoError(err, "could not create helper test repository")

		for _, identity := range []runtime.Identity{{
			descriptor.IdentityAttributeName:    "ocm.software/a",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}, {
			descriptor.IdentityAttributeName:    "ocm.software/b",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}, {
			descriptor.IdentityAttributeName:    "ocm.software/external",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}} {
			t.Run(identity.String(), func(t *testing.T) {
				r := require.New(t)
				_, err := helperRepo.GetComponentVersion(t.Context(),
					identity[descriptor.IdentityAttributeName],
					identity[descriptor.IdentityAttributeVersion],
				)
				r.NoError(err, "could not retrieve component version from test repository")
			})
		}
	})

	t.Run("construction with references targeting resolvers", func(t *testing.T) {
		r := require.New(t)
		tmp := t.TempDir()
		externalConstructorYAML := `
name: ocm.software/external
version: 1.0.0
provider:
  name: ocm.software
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I come from external!"
`
		externalConstructorYAMLFilePath := filepath.Join(tmp, "component-constructor-external.yaml")
		r.NoError(os.WriteFile(externalConstructorYAMLFilePath, []byte(externalConstructorYAML), 0o600))
		externalArchiveFilePath := filepath.Join(tmp, "transport-archive-external")

		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", externalConstructorYAMLFilePath,
			"--repository", externalArchiveFilePath,
			"--working-directory", tmp,
		), test.WithErrorOutput(logs))
		r.NoError(err, "could not construct component version with working directory")

		resolverConfigYAML := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: resolvers.config.ocm.software
  resolvers:
  - repository:
      type: CommonTransportFormat/v1
      filePath: %[1]s
      accessMode: readonly
    componentNamePattern: ocm.software/*
    `, externalArchiveFilePath)

		resolverConfigYAMLFilePath := filepath.Join(tmp, "config-with-resolver.yaml")
		r.NoError(os.WriteFile(resolverConfigYAMLFilePath, []byte(resolverConfigYAML), 0o600))

		constructorYAML = `
components:
- name: ocm.software/a
  version: 1.0.0
  provider:
    name: ocm.software
  resources:
    - name: my-resource
      type: blob
      input:
        type: utf8/v1
        text: "I come from A"
- name: ocm.software/b
  version: 1.0.0
  provider:
    name: ocm.software
  componentReferences:
    - name: b-to-a # internal reference
      version: 1.0.0
      componentName: ocm.software/a
    - name: external
      version: 1.0.0
      componentName: ocm.software/external # from external repository
  resources:
    - name: my-resource
      type: blob
      input:
        type: utf8/v1
        text: "I come from B"
`

		// Create a replacement test file to be added to the component version
		constructorYAMLFilePath := filepath.Join(tmp, "component-constructor-external-reference.yaml")
		r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

		cmd, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorYAMLFilePath,
			"--repository", archiveFilePath,
			"--working-directory", tmp,
			"--config", resolverConfigYAMLFilePath,
			"--external-component-version-copy-policy", string(componentversion.ExternalComponentVersionCopyPolicyCopyOrFail),
		), test.WithErrorOutput(logs))

		r.Equal(new(tmp), ocmctx.FromContext(cmd.Context()).FilesystemConfig().WorkingDirectory, "expected working directory to be set in ocm context automatically")

		r.NoError(err, "could not construct component version with working directory")

		fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
		r.NoError(err, "could not create test filesystem")
		archive := ctf.NewFileSystemCTF(fs)
		helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
		r.NoError(err, "could not create helper test repository")

		for _, identity := range []runtime.Identity{{
			descriptor.IdentityAttributeName:    "ocm.software/a",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}, {
			descriptor.IdentityAttributeName:    "ocm.software/b",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}, {
			descriptor.IdentityAttributeName:    "ocm.software/external",
			descriptor.IdentityAttributeVersion: "1.0.0",
		}} {
			t.Run(identity.String(), func(t *testing.T) {
				r := require.New(t)
				_, err := helperRepo.GetComponentVersion(t.Context(),
					identity[descriptor.IdentityAttributeName],
					identity[descriptor.IdentityAttributeVersion],
				)
				r.NoError(err, "could not retrieve component version from test repository")
			})
		}
	})
}

// Test_Add_Component_Version_Preserves_Source_Refs proves resource srcRefs from the
// constructor reach the stored component version.
func Test_Add_Component_Version_Preserves_Source_Refs(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	constructorYAML := `
name: acme.org/srcrefs
version: 1.0.0
provider:
  name: acme.org
sources:
  - name: src
    type: blob
    input:
      type: utf8/v1
      text: "source"
resources:
  - name: app
    type: blob
    relation: local
    srcRefs:
      - identitySelector:
          name: src
    input:
      type: utf8/v1
      text: "hello"
`
	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")

	// The sources deprecation warning is written to stderr and is expected here.
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	), test.WithErrorOutput(new(bytes.Buffer)))
	r.NoError(err, "could not construct component version")

	fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
	r.NoError(err, "could not create test filesystem")
	archive := ctf.NewFileSystemCTF(fs)
	helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err, "could not create helper test repository")

	desc, err := helperRepo.GetComponentVersion(t.Context(), "acme.org/srcrefs", "1.0.0")
	r.NoError(err, "could not retrieve component version from test repository")
	r.Len(desc.Component.Resources, 1, "expected one resource in component version")
	r.Len(desc.Component.Resources[0].SourceRefs, 1, "expected resource srcRefs to be preserved")
	r.Equal("src", desc.Component.Resources[0].SourceRefs[0].IdentitySelector["name"], "expected srcRef identity selector to match")
}

// Test_Add_Component_Version_Formats tests the different output formats for the add cv command
func Test_Add_Component_Version_Specification_Validation(t *testing.T) {
	for _, tt := range []struct {
		name          string
		constructor   string
		expectedError string
	}{
		{
			name: "missing required property in a known input type",
			constructor: `
resources:
  - name: my-file
    type: blob
    input:
      type: file/v1
`,
			expectedError: `input specification: type "file/v1" is invalid: path is required`,
		},
		{
			name: "missing required property in a known access type",
			constructor: `
resources:
  - name: my-image
    type: ociImage
    version: 1.0.0
    access:
      type: ociArtifact/v1
`,
			expectedError: `access specification: type "ociArtifact/v1" is invalid: imageReference is required`,
		},
		{
			name: "malformed property in a known access type",
			constructor: `
resources:
  - name: my-archive
    type: blob
    version: 1.0.0
    access:
      type: Wget/v1
      url: ftp://example.com/archive.tar.gz
`,
			expectedError: `access specification: type "Wget/v1" is invalid: url must use the http or https scheme`,
		},
		{
			name: "property of the wrong type in a known access type",
			constructor: `
resources:
  - name: my-archive
    type: blob
    version: 1.0.0
    access:
      type: Wget/v1
      url: https://example.com/archive.tar.gz
      noRedirect: maybe
`,
			expectedError: `access specification: type "Wget/v1" cannot be decoded`,
		},
		{
			name: "custom access types are not validated",
			constructor: `
resources:
  - name: my-custom-resource
    type: blob
    version: 1.0.0
    access:
      type: my.custom.access/v1
      whatever: true
`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tmp := t.TempDir()
			constructorPath := filepath.Join(tmp, "component-constructor.yaml")
			constructorYAML := `
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
` + tt.constructor
			r.NoError(os.WriteFile(constructorPath, []byte(constructorYAML), 0o600))

			_, err := test.OCM(t, test.WithArgs("add", "cv",
				"--constructor", constructorPath,
				"--repository", filepath.Join(tmp, "transport-archive"),
			))

			if tt.expectedError == "" {
				r.NoError(err)
				return
			}
			r.ErrorContains(err, tt.expectedError)
		})
	}
}

func Test_Add_Component_Version_Formats(t *testing.T) {
	r := require.New(t)
	tests := []struct {
		name           string
		outputArg      string
		expectedOutput string
		expectedError  bool
	}{
		{
			name: "Default Options (Table)",
			expectedOutput: ` COMPONENT                │ VERSION │ PROVIDER     
──────────────────────────┼─────────┼──────────────
 ocm.software/examples-01 │ 1.0.0   │ ocm.software 
`,
			expectedError: false,
		},
		{
			name:      "YAML output",
			outputArg: "--output=yaml",
			expectedOutput: `
- component:
    componentReferences: null
    name: ocm.software/examples-01
    provider: ocm.software
    repositoryContexts: null
    resources:
    - access:
        localReference: sha256:c3ab8ff13720e8ad9047dd39466b3c8974e592c2fa383d4a3960714caef0c4f2
        mediaType: text/plain; charset=utf-8
        type: LocalBlob/v1
      digest:
        hashAlgorithm: SHA-256
        normalisationAlgorithm: genericBlobDigest/v1
        value: c3ab8ff13720e8ad9047dd39466b3c8974e592c2fa383d4a3960714caef0c4f2
      name: my-file
      relation: local
      type: blob
      version: 1.0.0
    sources: null
    version: 1.0.0
  meta:
    schemaVersion: v2

`,
			expectedError: false,
		},
		{
			name:           "JSON output",
			outputArg:      "--output=json",
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:           "NDJSON output",
			outputArg:      "--output=ndjson",
			expectedOutput: "", // JSON output is handled differently
			expectedError:  false,
		},
		{
			name:      "tree output",
			outputArg: "--output=tree",
			expectedOutput: ` NESTING  COMPONENT                 VERSION  PROVIDER      IDENTITY                                    
 └─       ocm.software/examples-01  1.0.0    ocm.software  name=ocm.software/examples-01,version=1.0.0`,
			expectedError: false,
		},
		{
			name:           "Invalid output format",
			outputArg:      "--output=invalid",
			expectedOutput: "",
			expectedError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()

			// Create a test file to be added to the component version
			testFilePath := filepath.Join(tmp, "test-file.txt")
			r.NoError(os.WriteFile(testFilePath, []byte("foobar"), 0o600), "could not create test file")

			constructorYAML := fmt.Sprintf(`
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

			constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
			r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

			archiveFilePath := filepath.Join(tmp, "transport-archive")
			r := require.New(t)
			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			args := []string{
				"add", "cv",
				"--constructor", constructorYAMLFilePath,
				"--repository", archiveFilePath,
			}
			if tt.outputArg != "" {
				args = append(args, tt.outputArg)
			}
			_, err := test.OCM(t, test.WithArgs(args...), test.WithErrorOutput(logs), test.WithOutput(result))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			if tt.outputArg == "--output=json" || tt.outputArg == "--output=ndjson" {
				// Handle JSON output separately
				var resultJSON any
				decoder := jsontext.NewDecoder(result)
				r.NoError(json.UnmarshalDecode(decoder, &resultJSON), "failed to decode result JSON")

				component := map[string]any{
					"component": map[string]any{
						"componentReferences": nil,
						"name":                "ocm.software/examples-01",
						"provider":            "ocm.software",
						"repositoryContexts":  nil,
						"resources": []any{
							map[string]any{
								"name":     "my-file",
								"type":     "blob",
								"version":  "1.0.0",
								"relation": "local",
								"digest": map[string]any{
									"hashAlgorithm":          "SHA-256",
									"normalisationAlgorithm": "genericBlobDigest/v1",
									"value":                  "c3ab8ff13720e8ad9047dd39466b3c8974e592c2fa383d4a3960714caef0c4f2",
								},
								"access": map[string]any{
									"type":           "LocalBlob/v1",
									"mediaType":      "text/plain; charset=utf-8",
									"localReference": "sha256:c3ab8ff13720e8ad9047dd39466b3c8974e592c2fa383d4a3960714caef0c4f2",
								},
							},
						},
						"sources": nil,
						"version": "1.0.0",
					},
					"meta": map[string]any{
						"schemaVersion": "v2",
					},
				}

				switch {
				case strings.Contains(tt.outputArg, "--output=json"):
					r.EqualValues([]any{component}, resultJSON)
				case strings.Contains(tt.outputArg, "--output=ndjson"):
					r.EqualValues(component, resultJSON)
				}
			}

			logEntries, err := logs.List()
			r.NoError(err, "failed to list log entries")
			r.NotEmpty(logEntries, "expected log entries to be present")

			r.Equal(strings.TrimSpace(tt.expectedOutput), strings.TrimSpace(result.String()), "expected output")
		})
	}
}

func Test_Version(t *testing.T) {
	// The default (text) output must be human-readable and identify this binary
	// as the OCM v2 CLI. It is reachable both via the `version` subcommand and
	// the `--version` / `-v` root flag, which must all produce the same output.
	for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := require.New(t)
			var out bytes.Buffer
			_, err := test.OCM(t, test.WithArgs(args...), test.WithOutput(&out))
			r.NoError(err, "failed to run version")
			r.Contains(out.String(), "Open Component Model v2")
			r.Contains(out.String(), "(devel)")
		})
	}

	t.Run("legacyjson", func(t *testing.T) {
		r := require.New(t)
		var out bytes.Buffer
		_, err := test.OCM(t, test.WithArgs("version", "--output", "legacyjson"), test.WithOutput(&out))
		r.NoError(err, "failed to run version --format legacyjson")

		var info struct {
			GitVersion string `json:"gitVersion"`
		}
		r.NoError(json.Unmarshal(out.Bytes(), &info))
		r.Equal("(devel)", info.GitVersion)
	})
}

func Test_Download_Resource(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// Create a test file to be added to the component version
	testFilePath := filepath.Join(tmp, "test-file.txt")
	r.NoError(os.WriteFile(testFilePath, []byte("foobar"), 0o600), "could not create test file")

	constructorYAML := fmt.Sprintf(`
name: ocm.software/examples-01
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")

	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))

	r.NoError(err, "could not construct component version")

	logs := test.NewJSONLogReader()

	downloadTarget := filepath.Join(t.TempDir(), "downloaded-resource.txt")

	_, err = test.OCM(t, test.WithArgs("download", "resource",
		archiveFilePath+"//ocm.software/examples-01:1.0.0",
		"--identity", "name=my-file,version=1.0.0",
		"--output", downloadTarget),
		test.WithOutput(logs),
	)
	r.NoError(err, "failed to run download resource command")

	downloaded, err := os.ReadFile(downloadTarget)
	r.NoError(err, "failed to read downloaded resource file")
	r.Equal("foobar", string(downloaded), "expected downloaded resource content to match test file content")
}

func Test_Download_Resource_Filename(t *testing.T) {
	tmp := t.TempDir()

	testFilePath := filepath.Join(tmp, "test-file.txt")
	require.NoError(t, os.WriteFile(testFilePath, []byte("foobar"), 0o600))

	constructorYAML := fmt.Sprintf(`
name: ocm.software/download-filename-test
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: plain
    type: blob
    input:
      type: file/v1
      path: %[1]s
  - name: variant
    type: blob
    extraIdentity:
      architecture: amd64
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	require.NoError(t, os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))
	require.NoError(t, err, "could not construct component version")

	ref := archiveFilePath + "//ocm.software/download-filename-test:1.0.0"

	for _, tc := range []struct {
		name     string
		identity string
		wantFile string
	}{
		{
			name:     "fallback uses the resource name",
			identity: "name=plain",
			wantFile: "plain",
		},
		{
			name:     "fallback uses resource name even with extra identity",
			identity: "name=variant,architecture=amd64",
			wantFile: "variant",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			workDir := t.TempDir()
			t.Chdir(workDir)

			_, err := test.OCM(t, test.WithArgs("download", "resource", ref, "--identity", tc.identity))
			r.NoError(err)

			data, err := os.ReadFile(filepath.Join(workDir, tc.wantFile))
			r.NoError(err, "expected output file %q", tc.wantFile)
			r.Equal("foobar", string(data))
		})
	}

	t.Run("--output overrides the resource-name fallback", func(t *testing.T) {
		r := require.New(t)
		explicitTarget := filepath.Join(t.TempDir(), "explicit-output.bin")

		_, err := test.OCM(t, test.WithArgs("download", "resource",
			ref,
			"--identity", "name=plain",
			"--output", explicitTarget,
		))
		r.NoError(err)

		data, err := os.ReadFile(explicitTarget)
		r.NoError(err, "expected file at explicit --output path")
		r.Equal("foobar", string(data))
	})
}

func Test_Sign_And_Verify_Component_Version(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/examples-01", "1.0.0"
	// Create a test file to be added to the component version
	testFilePath := filepath.Join(tmp, "test-file.txt")
	r.NoError(os.WriteFile(testFilePath, []byte("foobar"), 0o600), "could not create test file")

	constructorYAML := fmt.Sprintf(`
name: %[1]s
version: %[2]s
provider:
  name: ocm.software
resources:
  - name: my-secure-resource
    type: blob
    input:
      type: utf8/v1
      text: "I want to be signed"
`, name, version, testFilePath)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")

	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))

	r.NoError(err, "could not construct component version")

	logs := test.NewJSONLogReader()

	signatureName := "test-signature"
	aKey := mustKey(t)
	cert := mustSelfSigned(t, "CN=signer", aKey)
	privateKeyPath, publicKeyChainPath := writeKeyAndChain(t, t.TempDir(), aKey, cert)

	ocmConfigYAML := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: %[1]s
    credentials:
    - type: Credentials/v1
      properties:
        public_key_pem_file: %[2]s
        private_key_pem_file: %[3]s
`, signatureName, publicKeyChainPath, privateKeyPath)

	ocmConfigFilePath := filepath.Join(tmp, "ocm-config.yaml")
	r.NoError(os.WriteFile(ocmConfigFilePath, []byte(ocmConfigYAML), 0o600))

	reference := archiveFilePath + "//" + name + ":" + version

	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference,
		"--signature", signatureName,
		"--config", ocmConfigFilePath),
		test.WithOutput(logs),
	)
	r.NoError(err, "failed to sign component version")

	// Signing without --normalisation must default to jsonNormalisation/v4alpha3:
	// the printed signature pins its own normalisation algorithm.
	r.Contains(logs.String(), "jsonNormalisation/v4alpha3",
		"signing without --normalisation must default to v4alpha3")

	// --normalisation only offers signable algorithms: the verify-only v1 and
	// the legacy v3 alias are rejected while parsing the flag.
	for _, algo := range []string{"jsonNormalisation/v1", "jsonNormalisation/v3"} {
		_, err = test.OCM(t, test.WithArgs("sign", "component-version",
			reference,
			"--signature", signatureName,
			"--normalisation", algo,
			"--config", ocmConfigFilePath),
		)
		r.ErrorContains(err, "expected one of", "%s must not be signable", algo)
	}

	const olderAlgorithmWarning = "older normalisation algorithm"
	verifyLogs := test.NewJSONLogReader()
	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference,
		"--signature", signatureName,
		"--config", ocmConfigFilePath),
		test.WithErrorOutput(verifyLogs),
	)
	r.NoError(err, "failed to verify component version")
	r.NotContains(verifyLogs.String(), olderAlgorithmWarning, "a default signature must not warn")

	// Trusting a signature under an older algorithm warns, recommending an upgrade.
	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference,
		"--signature", signatureName,
		"--normalisation", "jsonNormalisation/v4alpha1",
		"--force",
		"--config", ocmConfigFilePath),
	)
	r.NoError(err, "failed to re-sign component version with v4alpha1")
	verifyLogs = test.NewJSONLogReader()
	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference,
		"--signature", signatureName,
		"--config", ocmConfigFilePath),
		test.WithErrorOutput(verifyLogs),
	)
	r.NoError(err, "failed to verify v4alpha1 signature")
	r.Contains(verifyLogs.String(), olderAlgorithmWarning, "a v4alpha1 signature must warn")
}

func Test_Sign_With_Sigstore_Spec_Selects_Cosign_Handler(t *testing.T) {
	t.Setenv("SIGSTORE_ID_TOKEN", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")

	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/sigstore-wiring", "1.0.0"
	constructorYAML := fmt.Sprintf(`
name: %[1]s
version: %[2]s
provider:
  name: ocm.software
resources:
  - name: my-resource
    type: blob
    input:
      type: utf8/v1
      text: "wiring test"
`, name, version)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))
	r.NoError(err, "could not construct component version")

	ocmConfigFilePath := filepath.Join(tmp, "ocmconfig.yaml")
	r.NoError(os.WriteFile(ocmConfigFilePath, []byte(`
type: generic.config.ocm.software/v1
configurations:
- type: signing.config.ocm.software/v1alpha1
  signer:
    type: SigstoreSigningConfiguration/v1alpha1
`), 0o600))

	reference := archiveFilePath + "//" + name + ":" + version
	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference,
		"--signature", "sigstore-wiring-test",
		"--config", ocmConfigFilePath,
	))
	r.Error(err)
	r.Contains(err.Error(), "OIDC identity token required")
}

func Test_Sign_Signer_Selected_By_Signature(t *testing.T) {
	t.Setenv("SIGSTORE_ID_TOKEN", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")

	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/signer-per-signature", "1.0.0"
	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(fmt.Sprintf(`
name: %[1]s
version: %[2]s
provider:
  name: ocm.software
resources:
  - name: my-resource
    type: blob
    input:
      type: utf8/v1
      text: "signer selection test"
`, name, version)), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))
	r.NoError(err, "could not construct component version")

	// this should win
	ocmConfigFilePath := filepath.Join(tmp, "ocmconfig.yaml")
	r.NoError(os.WriteFile(ocmConfigFilePath, []byte(`
type: generic.config.ocm.software/v1
configurations:
- type: signing.config.ocm.software/v1alpha1
  signature: release
  signer:
    type: SigstoreSigningConfiguration/v1alpha1
- type: signing.config.ocm.software/v1alpha1
  signer:
    type: RSASigningConfiguration/v1alpha1
`), 0o600))

	reference := archiveFilePath + "//" + name + ":" + version

	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference,
		"--signature", "release",
		"--config", ocmConfigFilePath,
	))
	r.ErrorContains(err, "OIDC identity token required")

	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference,
		"--signature", "internal",
		"--config", ocmConfigFilePath,
	))
	r.ErrorContains(err, "private key not found")
}

func Test_Sign_With_Deprecated_Signer_Spec_Flag_Fails(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	signerSpecFilePath := filepath.Join(tmp, "signer-spec.yaml")
	r.NoError(os.WriteFile(signerSpecFilePath,
		[]byte("type: RSASigningConfiguration/v1alpha1\n"), 0o600))

	_, err := test.OCM(t, test.WithArgs("sign", "component-version",
		filepath.Join(tmp, "transport-archive")+"//ocm.software/whatever:1.0.0",
		"--signer-spec", signerSpecFilePath,
	))
	r.Error(err)
	r.Contains(err.Error(), "--signer-spec is no longer supported")
	r.Contains(err.Error(), "signing.config.ocm.software/v1alpha1")
}

func Test_Verify_With_Deprecated_Verifier_Spec_Flag_Fails(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	verifierSpecFilePath := filepath.Join(tmp, "verifier-spec.yaml")
	r.NoError(os.WriteFile(verifierSpecFilePath,
		[]byte("type: RSASigningConfiguration/v1alpha1\n"), 0o600))

	_, err := test.OCM(t, test.WithArgs("verify", "component-version",
		filepath.Join(tmp, "transport-archive")+"//ocm.software/whatever:1.0.0",
		"--verifier-spec", verifierSpecFilePath,
	))
	r.Error(err)
	r.Contains(err.Error(), "--verifier-spec is no longer supported")
	r.Contains(err.Error(), "signing.config.ocm.software/v1alpha1")
}

func Test_Verify_Verifier_Selected_By_Signature(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/verifier-per-signature", "1.0.0"
	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(fmt.Sprintf(`
name: %[1]s
version: %[2]s
provider:
  name: ocm.software
resources:
  - name: my-resource
    type: blob
    input:
      type: utf8/v1
      text: "verifier selection test"
`, name, version)), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))
	r.NoError(err, "could not construct component version")

	// Sign twice so the descriptor carries two differently named signatures.
	privateKeyPath, _ := writeKeyAndChain(t, t.TempDir(), mustKey(t))
	signConfigFilePath := filepath.Join(tmp, "sign.ocmconfig.yaml")
	r.NoError(os.WriteFile(signConfigFilePath, []byte(fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: release
    credentials:
    - type: Credentials/v1
      properties:
        private_key_pem_file: %[1]q
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: internal
    credentials:
    - type: Credentials/v1
      properties:
        private_key_pem_file: %[1]q
`, privateKeyPath)), 0o600))

	reference := archiveFilePath + "//" + name + ":" + version
	for _, signature := range []string{"release", "internal"} {
		_, err = test.OCM(t, test.WithArgs("sign", "component-version",
			reference,
			"--signature", signature,
			"--config", signConfigFilePath,
		))
		r.NoError(err, "could not sign component version with signature %q", signature)
	}

	verifyConfigFilePath := filepath.Join(tmp, "verify.ocmconfig.yaml")
	r.NoError(os.WriteFile(verifyConfigFilePath, append([]byte(`
type: generic.config.ocm.software/v1
configurations:
- type: signing.config.ocm.software/v1alpha1
  signature: release
  verifier:
    type: RSASigningConfiguration/v1alpha1
- type: signing.config.ocm.software/v1alpha1
  verifier:
    type: NonExistentVerificationConfiguration/v1alpha1
`), signCfgCredentials(privateKeyPath)...), 0o600))

	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference,
		"--signature", "release",
		"--config", verifyConfigFilePath,
	))
	r.NoError(err, "the working RSA verifier must be selected for the release signature")

	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference,
		"--signature", "internal",
		"--config", verifyConfigFilePath,
	))
	r.ErrorContains(err, `no signing handler plugin registered for type "NonExistentVerificationConfiguration/v1alpha1"`,
		"the unscoped entry must be the fallback for every other signature")

	// Without --signature both signatures are verified concurrently, each
	// resolving its own verifier.
	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference,
		"--config", verifyConfigFilePath,
	))
	r.ErrorContains(err, `no signing handler plugin registered for type "NonExistentVerificationConfiguration/v1alpha1"`)
}

func Test_Verify_Credentials_Are_Resolved_Per_Signature(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/credentials-per-signature", "1.0.0"
	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(fmt.Sprintf(`
name: %[1]s
version: %[2]s
provider:
  name: ocm.software
resources:
  - name: my-resource
    type: blob
    input:
      type: utf8/v1
      text: "credential selection test"
`, name, version)), 0o600))

	archiveFilePath := filepath.Join(tmp, "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", archiveFilePath,
	))
	r.NoError(err, "could not construct component version")

	privateKeyPath, _ := writeKeyAndChain(t, t.TempDir(), mustKey(t))
	reference := archiveFilePath + "//" + name + ":" + version

	scopedTo := func(path string, signatures ...string) string {
		var b []byte
		b = append(b, "\ntype: generic.config.ocm.software/v1\nconfigurations:\n- type: credentials.config.ocm.software\n  consumers:\n"...)
		for _, signature := range signatures {
			b = fmt.Appendf(b, `  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: %[1]q
    credentials:
    - type: Credentials/v1
      properties:
        private_key_pem_file: %[2]q
`, signature, privateKeyPath)
		}
		r.NoError(os.WriteFile(path, b, 0o600))
		return path
	}

	prodOnly := scopedTo(filepath.Join(tmp, "prod-only.yaml"), "prod")
	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference, "--signature", "prod", "--config", prodOnly,
	))
	r.NoError(err)

	defaultOnly := scopedTo(filepath.Join(tmp, "default-only.yaml"), "default")
	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference, "--config", defaultOnly,
	))
	r.ErrorContains(err, "missing public key",
		"a credential scoped to another signature name must not be used")

	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference, "--config", prodOnly,
	))
	r.NoError(err)

	_, err = test.OCM(t, test.WithArgs("sign", "component-version",
		reference, "--signature", "dev",
		"--config", scopedTo(filepath.Join(tmp, "dev-only.yaml"), "dev"),
	))
	r.NoError(err)

	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference, "--config", prodOnly,
	))
	r.ErrorContains(err, "missing public key",
		"verifying every signature must fail while dev has no credential entry")

	both := scopedTo(filepath.Join(tmp, "both.yaml"), "prod", "dev")
	_, err = test.OCM(t, test.WithArgs("verify", "component-version",
		reference, "--config", both,
	))
	r.NoError(err, "one entry per signature name verifies every signature")
}

func Test_Verify_PEM_SignerIdentity(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	name, version := "ocm.software/pem-signer-identity", "1.0.0"
	constructorPath := filepath.Join(tmp, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(
		"name: %s\nversion: %s\nprovider:\n  name: ocm.software\nresources:\n- name: res\n  type: blob\n  input:\n    type: utf8/v1\n    text: test\n",
		name, version)), 0o600))
	archivePath := filepath.Join(tmp, "ctf")
	_, err := test.OCM(t, test.WithArgs("add", "cv", "--constructor", constructorPath, "--repository", archivePath))
	r.NoError(err)
	reference := archivePath + "//" + name + ":" + version

	rootKey := mustKey(t)
	rootCert := mustSelfSigned(t, "test-root", rootKey)
	releaseKey := mustKey(t)
	releaseCert := mustLeafCert(t, pkix.Name{CommonName: "release-signer", Organization: []string{"Acme"}}, rootCert, rootKey, &releaseKey.PublicKey)
	otherKey := mustKey(t)
	otherCert := mustLeafCert(t, pkix.Name{CommonName: "other-signer", Organization: []string{"Acme"}}, rootCert, rootKey, &otherKey.PublicKey)

	keyDir := t.TempDir()
	rootPath := writeCertsPEM(t, keyDir, "root.pem", rootCert)
	releaseKeyPath, releaseChainPath := writeKeyAndChain(t, t.TempDir(), releaseKey, releaseCert)
	otherKeyPath, otherChainPath := writeKeyAndChain(t, t.TempDir(), otherKey, otherCert)
	barePubPath := filepath.Join(keyDir, "release.pub")
	writePEMFile(t, barePubPath, "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&releaseKey.PublicKey))

	writeCfg := func(label, body string) string {
		p := filepath.Join(tmp, strings.ReplaceAll(label, " ", "-")+".yaml")
		r.NoError(os.WriteFile(p, []byte("type: generic.config.ocm.software/v1\nconfigurations:\n"+body), 0o600))
		return p
	}
	rsaConsumer := func(sig, keyProp, path string) string {
		return fmt.Sprintf("  - identity:\n      type: RSA/v1alpha1\n      algorithm: RSASSA-PSS\n      signature: %s\n    credentials:\n    - type: Credentials/v1\n      properties:\n        %s: %q\n", sig, keyProp, path)
	}
	pemSigner := func(sig string) string {
		return fmt.Sprintf("- type: signing.config.ocm.software/v1alpha1\n  signature: %s\n  signer:\n    type: RSASigningConfiguration/v1alpha1\n    signatureEncodingPolicy: PEM\n", sig)
	}

	signCfg := writeCfg("sign", "- type: credentials.config.ocm.software\n  consumers:\n"+
		fmt.Sprintf("  - identity:\n      type: RSA/v1alpha1\n      algorithm: RSASSA-PSS\n      signature: default\n    credentials:\n    - type: Credentials/v1\n      properties:\n        private_key_pem_file: %q\n        public_key_pem_file: %q\n", otherKeyPath, otherChainPath)+
		fmt.Sprintf("  - identity:\n      type: RSA/v1alpha1\n      algorithm: RSASSA-PSS\n      signature: release-signer\n    credentials:\n    - type: Credentials/v1\n      properties:\n        private_key_pem_file: %q\n        public_key_pem_file: %q\n", releaseKeyPath, releaseChainPath)+
		rsaConsumer("plain-bare", "private_key_pem_file", releaseKeyPath)+
		pemSigner("default")+pemSigner("release-signer"))
	for _, sigName := range []string{"default", "release-signer", "plain-bare"} {
		_, err := test.OCM(t, test.WithArgs("sign", "cv", reference, "--signature", sigName, "--config", signCfg))
		r.NoError(err, "sign %s", sigName)
	}

	verifyCreds := "- type: credentials.config.ocm.software\n  consumers:\n" +
		rsaConsumer("default", "public_key_pem_file", rootPath) +
		rsaConsumer("release-signer", "public_key_pem_file", rootPath) +
		rsaConsumer("plain-bare", "public_key_pem_file", barePubPath)
	credsOnlyCfg := writeCfg("verify-creds-only", verifyCreds)

	t.Run("default verifier checks signature name for PEM signatures", func(t *testing.T) {
		r := require.New(t)
		_, err := test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "release-signer", "--config", credsOnlyCfg))
		r.NoError(err)

		_, err = test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "default", "--config", credsOnlyCfg))
		r.ErrorContains(err, `does not match the signature name "default"`)
	})

	t.Run("certificateSubject and certificateSubjectRegexp on verifier", func(t *testing.T) {
		for _, tc := range []struct {
			name, verifier, wantErr string
		}{
			{name: "matching CN", verifier: "certificateSubject: CN=other-signer"},
			{name: "matching partial DN", verifier: "certificateSubject: O=Acme"},
			{name: "mismatching CN", verifier: "certificateSubject: CN=wrong-signer", wantErr: `does not match certificateSubject "CN=wrong-signer"`},
			{name: "matching anchored regexp", verifier: "certificateSubjectRegexp: CN=other-.*,O=Acme"},
			{name: "partial regexp fails", verifier: "certificateSubjectRegexp: O=Acme", wantErr: "does not match certificateSubjectRegexp"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				cfg := writeCfg("verify-"+tc.name, verifyCreds+"- type: signing.config.ocm.software/v1alpha1\n  verifier:\n    type: RSASigningConfiguration/v1alpha1\n    "+tc.verifier+"\n")
				_, err := test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "default", "--config", cfg))
				if tc.wantErr != "" {
					r.ErrorContains(err, tc.wantErr)
					return
				}
				r.NoError(err)
			})
		}
	})

	t.Run("scoped verifier isolates plain bare-key signatures from PEM restriction", func(t *testing.T) {
		r := require.New(t)
		unscopedCfg := writeCfg("verify-unscoped", verifyCreds+"- type: signing.config.ocm.software/v1alpha1\n  verifier:\n    type: RSASigningConfiguration/v1alpha1\n    certificateSubject: O=Acme\n")
		_, err := test.OCM(t, test.WithArgs("verify", "cv", reference, "--config", unscopedCfg))
		r.ErrorContains(err, "neither the plain signature nor the public key in the credentials carries a certificate")

		scopedCfg := writeCfg("verify-scoped", verifyCreds+"- type: signing.config.ocm.software/v1alpha1\n  signature: default\n  verifier:\n    type: RSASigningConfiguration/v1alpha1\n    certificateSubject: CN=other-signer\n")
		_, err = test.OCM(t, test.WithArgs("verify", "cv", reference, "--config", scopedCfg))
		r.NoError(err)
	})

	t.Run("plain signature with certificate credentials", func(t *testing.T) {
		r := require.New(t)
		plainCertCreds := "- type: credentials.config.ocm.software\n  consumers:\n" + rsaConsumer("plain-bare", "public_key_pem_file", releaseChainPath)
		_, err := test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "plain-bare", "--config", writeCfg("plain-cert", plainCertCreds)))
		r.NoError(err)

		_, err = test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "plain-bare", "--config", writeCfg("plain-cert-match", plainCertCreds+"- type: signing.config.ocm.software/v1alpha1\n  signature: plain-bare\n  verifier:\n    type: RSASigningConfiguration/v1alpha1\n    certificateSubject: CN=release-signer\n")))
		r.NoError(err)

		_, err = test.OCM(t, test.WithArgs("verify", "cv", reference, "--signature", "plain-bare", "--config", writeCfg("plain-cert-mismatch", plainCertCreds+"- type: signing.config.ocm.software/v1alpha1\n  signature: plain-bare\n  verifier:\n    type: RSASigningConfiguration/v1alpha1\n    certificateSubject: CN=other-signer\n")))
		r.ErrorContains(err, `does not match certificateSubject "CN=other-signer"`)
	})
}

// signCfgCredentials returns the credential configuration entries shared by the
// signing tests, holding the RSA private key for both signature names.
func signCfgCredentials(privateKeyPath string) []byte {
	return fmt.Appendf(nil, `- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: release
    credentials:
    - type: Credentials/v1
      properties:
        private_key_pem_file: %[1]q
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: internal
    credentials:
    - type: Credentials/v1
      properties:
        private_key_pem_file: %[1]q
`, privateKeyPath)
}

// Test_Add_Component_Version_Docker_Credentials tests the use of docker credentials in the add cv command
func Test_Add_Component_Version_Docker_Credentials(t *testing.T) {
	tmp := t.TempDir()

	// Create a test file to be added to the component version
	testFilePath := filepath.Join(tmp, "test-file.txt")
	require.NoError(t, os.WriteFile(testFilePath, []byte("foobar"), 0o600), "could not create test file")

	constructorYAML := fmt.Sprintf(`
name: ocm.software/examples-docker-creds
version: 1.0.0
provider:
  name: ocm.software
resources:
  - name: my-file
    type: blob
    input:
      type: file/v1
      path: %[1]s
`, testFilePath)

	constructorPath := filepath.Join(tmp, "component-constructor.yaml")
	require.NoError(t, os.WriteFile(constructorPath, []byte(constructorYAML), 0o600))

	t.Run("valid credentials", func(t *testing.T) {
		r := require.New(t)
		// Create a dummy docker config file
		dockerConfigContent := `{
        "auths": {
            "localhost": {
                "auth": "dXNlcm5hbWU6cGFzc3dvcmQ="
            }
        }
    }`
		dockerConfigPath := filepath.Join(tmp, "docker-config-valid.json")
		r.NoError(os.WriteFile(dockerConfigPath, []byte(dockerConfigContent), 0o600))

		// Create OCM config file referencing the docker config
		ocmConfigContent := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  repositories:
  - repository:
      type: DockerConfig/v1
      dockerConfigFile: %[1]s
      propagateConsumerIdentity: true
`, dockerConfigPath)
		ocmConfigPath := filepath.Join(tmp, "ocm-config-valid.yaml")
		r.NoError(os.WriteFile(ocmConfigPath, []byte(ocmConfigContent), 0o600))

		// Run command with config
		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorPath,
			"--repository", "localhost:12345/test-repo",
			"--config", ocmConfigPath,
		), test.WithErrorOutput(logs))

		// We expect an error because localhost:12345 is not reachable, but we should not see the "missing hostname" error
		r.Error(err)
		r.NotContains(err.Error(), "missing \"hostname\" in identity", "should not fail with missing hostname in identity")
	})

	t.Run("missing credentials in docker config", func(t *testing.T) {
		r := require.New(t)
		// Create a dummy docker config file with unrelated auths
		dockerConfigContent := `{
        "auths": {
            "otherhost": {
                "auth": "dXNlcm5hbWU6cGFzc3dvcmQ="
            }
        }
    }`
		dockerConfigPath := filepath.Join(tmp, "docker-config-missing.json")
		r.NoError(os.WriteFile(dockerConfigPath, []byte(dockerConfigContent), 0o600))

		// Create OCM config file referencing the docker config
		ocmConfigContent := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  repositories:
  - repository:
      type: DockerConfig/v1
      dockerConfigFile: %[1]s
      propagateConsumerIdentity: true
`, dockerConfigPath)
		ocmConfigPath := filepath.Join(tmp, "ocm-config-missing.yaml")
		r.NoError(os.WriteFile(ocmConfigPath, []byte(ocmConfigContent), 0o600))

		// Run command with config
		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorPath,
			"--repository", "localhost:12345/test-repo",
			"--config", ocmConfigPath,
		), test.WithErrorOutput(logs))

		// We expect an error because localhost:12345 is not reachable.
		// ResolveV1DockerConfigCredentials should return nil, nil
		// and the process should continue to try to connect (and fail).
		r.Error(err)
		r.NotContains(err.Error(), "missing \"hostname\" in identity", "should not fail with missing hostname in identity")
		r.NotErrorIs(err, credentials.ErrNoIndirectCredentials, "should not fail with ErrNoIndirectCredentials")
	})

	t.Run("invalid inline docker config", func(t *testing.T) {
		r := require.New(t)
		// Create OCM config file referencing invalid inline docker config
		ocmConfigContent := `
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  repositories:
  - repository:
      type: DockerConfig/v1
      dockerConfig: "{ invalid json"
      propagateConsumerIdentity: true
`
		ocmConfigPath := filepath.Join(tmp, "ocm-config-invalid-inline.yaml")
		r.NoError(os.WriteFile(ocmConfigPath, []byte(ocmConfigContent), 0o600))

		// Run command with config
		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorPath,
			"--repository", "localhost:12345/test-repo",
			"--config", ocmConfigPath,
		), test.WithErrorOutput(logs))

		// We expect an error due to invalid JSON configuration
		r.Error(err)
		r.NotContains(err.Error(), "missing \"hostname\" in identity", "should not fail with missing hostname in identity")
		r.Contains(err.Error(), "failed to create inline config store", "should fail with inline config creation error")
		r.ErrorIs(err, credentials.ErrUnknown, "should fail with ErrUnknown from inline config creation")
	})
}

func mustKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return k
}

func mustSelfSigned(t *testing.T, cn string, key *rsa.PrivateKey) *x509.Certificate {
	t.Helper()
	return mustCert(t, pkix.Name{CommonName: cn}, nil, key, &key.PublicKey, true)
}

func mustLeafCert(t *testing.T, subject pkix.Name, parent *x509.Certificate, parentKey *rsa.PrivateKey, pub *rsa.PublicKey) *x509.Certificate {
	t.Helper()
	return mustCert(t, subject, parent, parentKey, pub, false)
}

func mustCert(t *testing.T, subject pkix.Name, parent *x509.Certificate, parentKey *rsa.PrivateKey, pub *rsa.PublicKey, isCA bool) *x509.Certificate {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          n,
		Subject:               subject,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	if isCA {
		tmpl.KeyUsage |= x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func writeKeyAndChain(t *testing.T, dir string, priv *rsa.PrivateKey, chain ...*x509.Certificate) (privPath, chainPath string) {
	t.Helper()
	privPath = filepath.Join(dir, "key.pem")
	writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(priv))
	chainPath = writeCertsPEM(t, dir, "chain.pem", chain...)
	return
}

func writePEMFile(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600))
}

func writeCertsPEM(t *testing.T, dir, name string, certs ...*x509.Certificate) string {
	t.Helper()
	var b []byte
	for _, c := range certs {
		b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, b, 0o600))
	return p
}

// Test_Transfer_Component_Version_With_Local_Blob tests transferring a component from source to target
// repository and verifies that local blob resources are properly transferred and accessible.
func Test_Transfer_Component_Version_With_Local_Blob(t *testing.T) {
	r := require.New(t)
	logs := test.NewJSONLogReader()
	tmp := t.TempDir()

	// Create a test file to be added as a local blob resource
	testContent := "Hello, this is a local blob resource that should be transferred!"
	testFilePath := filepath.Join(tmp, "test-blob.txt")
	r.NoError(os.WriteFile(testFilePath, []byte(testContent), 0o600), "could not create test file")

	// Create component constructor with local blob resource
	componentName := "ocm.software/test-transfer-blob"
	componentVersion := "1.0.0"
	resourceName := "test-blob-resource"

	constructorYAML := fmt.Sprintf(`
name: %s
version: %s
provider:
  name: ocm.software
resources:
  - name: %s
    type: blob
    input:
      type: file/v1
      path: %s
`, componentName, componentVersion, resourceName, testFilePath)

	constructorYAMLFilePath := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

	// Create source repository and add component with local blob
	sourceArchivePath := filepath.Join(tmp, "source-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", constructorYAMLFilePath,
		"--repository", sourceArchivePath,
	), test.WithErrorOutput(logs))
	r.NoError(err, "could not construct component version in source repository")

	// Verify source repository setup
	sourceFS, err := filesystem.NewFS(sourceArchivePath, os.O_RDONLY)
	r.NoError(err, "could not create source filesystem")
	sourceArchive := ctf.NewFileSystemCTF(sourceFS)
	sourceRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(sourceArchive)))
	r.NoError(err, "could not create source repository")

	sourceDesc, err := sourceRepo.GetComponentVersion(t.Context(), componentName, componentVersion)
	r.NoError(err, "could not retrieve component version from source repository")
	r.Len(sourceDesc.Component.Resources, 1, "expected one resource in source component version")
	r.Equal("LocalBlob/v1", sourceDesc.Component.Resources[0].Access.GetType().String(), "expected local blob access type")

	// Transfer component version to target repository
	targetArchivePath := filepath.Join(tmp, "target-archive")
	sourceRef := fmt.Sprintf("ctf::%s//%s:%s", sourceArchivePath, componentName, componentVersion)
	targetRef := fmt.Sprintf("ctf::%s", targetArchivePath)

	transferLogs := test.NewJSONLogReader()
	_, err = test.OCM(t, test.WithArgs("transfer", "component-version", sourceRef, targetRef),
		test.WithErrorOutput(transferLogs))
	r.NoError(err, "transfer component version should succeed")

	// Verify transfer success in logs
	transferLogEntries, err := transferLogs.List()
	r.NoError(err, "failed to list transfer log entries")
	found := false
	for _, entry := range transferLogEntries {
		if strings.Contains(fmt.Sprint(entry), "transfer completed successfully") {
			found = true
			break
		}
	}
	r.True(found, "expected transfer success log message")

	// Verify component version exists in target repository
	targetFS, err := filesystem.NewFS(targetArchivePath, os.O_RDONLY)
	r.NoError(err, "could not create target filesystem")
	targetArchive := ctf.NewFileSystemCTF(targetFS)
	targetRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(targetArchive)))
	r.NoError(err, "could not create target repository")

	targetDesc, err := targetRepo.GetComponentVersion(t.Context(), componentName, componentVersion)
	r.NoError(err, "could not retrieve component version from target repository")

	// Verify component metadata
	r.Equal(componentName, targetDesc.Component.Name, "expected component name to match")
	r.Equal(componentVersion, targetDesc.Component.Version, "expected component version to match")
	r.Len(targetDesc.Component.Resources, 1, "expected one resource in target component version")
	r.Equal(resourceName, targetDesc.Component.Resources[0].Name, "expected resource name to match")
	r.Equal("blob", targetDesc.Component.Resources[0].Type, "expected resource type to match")
	r.Equal("LocalBlob/v1", targetDesc.Component.Resources[0].Access.GetType().String(), "expected resource access type to match")

	// Verify local blob resource content is accessible from target repository
	resourceIdentity := targetDesc.Component.Resources[0].ToIdentity()
	targetBlob, _, err := targetRepo.GetLocalResource(t.Context(), componentName, componentVersion, resourceIdentity)
	r.NoError(err, "could not retrieve local resource from target repository")

	var targetContent bytes.Buffer
	r.NoError(blob.Copy(&targetContent, targetBlob))
	r.Equal(testContent, targetContent.String(), "expected local blob content to match original test file content")
}

// Test_Add_Component_Version_With_Reference_Digest tests adding a component version
// with a reference that includes a digest for verification.
func Test_Add_Component_Version_With_Reference_Digest(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// First, create the referenced component to get its calculated digest
	referencedConstructorYAML := `
name: ocm.software/referenced
version: 1.0.0
provider:
  name: ocm.software
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I am a referenced component!"
`
	referencedConstructorYAMLFilePath := filepath.Join(tmp, "referenced-constructor.yaml")
	r.NoError(os.WriteFile(referencedConstructorYAMLFilePath, []byte(referencedConstructorYAML), 0o600))
	archiveFilePath := filepath.Join(tmp, "transport-archive")

	logs := test.NewJSONLogReader()
	_, err := test.OCM(t, test.WithArgs("add", "cv",
		"--constructor", referencedConstructorYAMLFilePath,
		"--repository", archiveFilePath,
	), test.WithErrorOutput(logs))
	r.NoError(err, "could not construct referenced component version")

	// Get the calculated digest from the referenced component
	fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
	r.NoError(err, "could not create test filesystem")
	archive := ctf.NewFileSystemCTF(fs)
	helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err, "could not create helper test repository")

	referencedDesc, err := helperRepo.GetComponentVersion(t.Context(), "ocm.software/referenced", "1.0.0")
	r.NoError(err, "could not retrieve referenced component version")

	// Now create a component with a reference that includes the correct digest
	t.Run("construction with matching reference digest succeeds", func(t *testing.T) {
		r := require.New(t)
		// We need to calculate the digest - the referenced component doesn't have it stored.
		// Create a component referencing it and let it calculate the digest.
		constructorYAML := `
name: ocm.software/referencing-no-digest
version: 1.0.0
provider:
  name: ocm.software
componentReferences:
  - name: referenced
    version: 1.0.0
    componentName: ocm.software/referenced
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I reference another component"
`
		constructorYAMLFilePath := filepath.Join(tmp, "referencing-no-digest-constructor.yaml")
		r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorYAMLFilePath,
			"--repository", archiveFilePath,
		), test.WithErrorOutput(logs))
		r.NoError(err, "could not construct component version with reference")

		// Get the digest from the constructed reference
		fs, err := filesystem.NewFS(archiveFilePath, os.O_RDONLY)
		r.NoError(err, "could not create test filesystem")
		archive := ctf.NewFileSystemCTF(fs)
		helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
		r.NoError(err, "could not create helper test repository")

		referencingDesc, err := helperRepo.GetComponentVersion(t.Context(), "ocm.software/referencing-no-digest", "1.0.0")
		r.NoError(err, "could not retrieve referencing component version")
		r.Len(referencingDesc.Component.References, 1, "expected one reference")
		calculatedDigest := referencingDesc.Component.References[0].Digest
		r.NotEmpty(calculatedDigest.Value, "expected digest to be calculated")

		// Now create another component with the digest explicitly specified
		constructorWithDigestYAML := fmt.Sprintf(`
name: ocm.software/referencing-with-digest
version: 1.0.0
provider:
  name: ocm.software
componentReferences:
  - name: referenced
    version: 1.0.0
    componentName: ocm.software/referenced
    digest:
      hashAlgorithm: %s
      normalisationAlgorithm: %s
      value: %s
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I reference another component with explicit digest"
`, calculatedDigest.HashAlgorithm, calculatedDigest.NormalisationAlgorithm, calculatedDigest.Value)
		constructorWithDigestYAMLFilePath := filepath.Join(tmp, "referencing-with-digest-constructor.yaml")
		r.NoError(os.WriteFile(constructorWithDigestYAMLFilePath, []byte(constructorWithDigestYAML), 0o600))

		logs = test.NewJSONLogReader()
		_, err = test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorWithDigestYAMLFilePath,
			"--repository", archiveFilePath,
		), test.WithErrorOutput(logs))
		r.NoError(err, "could not construct component version with explicit digest")

		// Verify the digest was preserved
		referencingWithDigestDesc, err := helperRepo.GetComponentVersion(t.Context(), "ocm.software/referencing-with-digest", "1.0.0")
		r.NoError(err, "could not retrieve component version with explicit digest")
		r.Len(referencingWithDigestDesc.Component.References, 1, "expected one reference")
		r.Equal(calculatedDigest.Value, referencingWithDigestDesc.Component.References[0].Digest.Value, "expected digest to match")
	})

	t.Run("construction with mismatched reference digest fails", func(t *testing.T) {
		r := require.New(t)
		constructorYAML := `
name: ocm.software/referencing-wrong-digest
version: 1.0.0
provider:
  name: ocm.software
componentReferences:
  - name: referenced
    version: 1.0.0
    componentName: ocm.software/referenced
    digest:
      hashAlgorithm: SHA-256
      normalisationAlgorithm: jsonNormalisation/v4alpha1
      value: wrong-digest-value-that-will-not-match
resources:
- name: my-resource
  type: blob
  input:
    type: utf8/v1
    text: "I reference with wrong digest"
`
		constructorYAMLFilePath := filepath.Join(tmp, "referencing-wrong-digest-constructor.yaml")
		r.NoError(os.WriteFile(constructorYAMLFilePath, []byte(constructorYAML), 0o600))

		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("add", "cv",
			"--constructor", constructorYAMLFilePath,
			"--repository", archiveFilePath,
		), test.WithErrorOutput(logs))
		r.Error(err, "expected error for mismatched digest")
		r.Contains(err.Error(), "digest mismatch", "expected digest mismatch error")
	})

	// Verify referenced component is still accessible
	_ = referencedDesc
}

func Test_Get_Config(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		configsYAML    []string
		expectedOutput string
		expectedError  bool
	}{
		{
			name: "no config - only default temp folder is output",
			args: []string{"get", "config"},
			expectedOutput: fmt.Sprintf(`configurations:
- tempFolder: %s
  type: filesystem.config.ocm.software/v1alpha1
type: generic.config.ocm.software/v1
`, os.TempDir()),
		},
		{
			name: "filesystem config - yaml output",
			args: []string{"get", "config"},
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/custom
  workingDirectory: /work`},
			expectedOutput: `configurations:
- tempFolder: /tmp/custom
  type: filesystem.config.ocm.software/v1alpha1
  workingDirectory: /work
type: generic.config.ocm.software/v1
`,
		},
		{
			name: "filesystem config - merge multiple files",
			args: []string{"get", "config"},
			// Config file combination covers: a value that gets overridden, a value that is preserved, and a value that is added from the second file
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/overridden
  workingDirectory: /work
- type: http.config.ocm.software/v1alpha1
  timeout: 60s
`, `
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/custom
  workingDirectory: /work`},
			expectedOutput: `configurations:
- tempFolder: /tmp/custom
  type: filesystem.config.ocm.software/v1alpha1
  workingDirectory: /work
- timeout: 1m0s
  type: http.config.ocm.software/v1alpha1
type: generic.config.ocm.software/v1
`,
		},
		{
			name: "filesystem config - json output",
			args: []string{"get", "config", "--output=json"},
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/custom
  workingDirectory: /work`},
			expectedOutput: `{
  "type": "generic.config.ocm.software/v1",
  "configurations": [
    {
      "type": "filesystem.config.ocm.software/v1alpha1",
      "tempFolder": "/tmp/custom",
      "workingDirectory": "/work"
    }
  ]
}`,
		},
		{
			name: "filesystem config - ndjson output",
			args: []string{"get", "config", "--output=ndjson"},
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/custom
  workingDirectory: /work`},
			expectedOutput: `{"type":"generic.config.ocm.software/v1","configurations":[{"type":"filesystem.config.ocm.software/v1alpha1","tempFolder":"/tmp/custom","workingDirectory":"/work"}]}`,
		},
		{
			name: "multiple config types",
			args: []string{"get", "config"},
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/test
- type: http.config.ocm.software/v1alpha1
  timeout: 60s`},
			expectedOutput: `configurations:
- tempFolder: /tmp/test
  type: filesystem.config.ocm.software/v1alpha1
- timeout: 1m0s
  type: http.config.ocm.software/v1alpha1
type: generic.config.ocm.software/v1
`,
		},
		{
			name: "all config types populated",
			args: []string{"get", "config"},
			configsYAML: []string{`
type: generic.config.ocm.software/v1
configurations:
- type: filesystem.config.ocm.software/v1alpha1
  tempFolder: /tmp/custom
  workingDirectory: /workspace
- type: http.config.ocm.software/v1alpha1
  timeout: 45s
- type: resolvers.config.ocm.software/v1alpha1
  resolvers:
  - repository:
      type: CommonTransportFormat/v1
      filePath: /some/archive
    componentNamePattern: "ocm.software/*"
    versionConstraint: ">=1.0.0"
- type: extract.oci.artifact.ocm.software/v1alpha1
  rules:
  - filename: output.tar
    layerSelectors:
    - matchProperties:
        layer.mediaType: application/vnd.oci.image.layer.v1.tar+gzip
      matchExpressions:
      - key: layer.index
        operator: In
        values: ["0"]
- type: ocm.config.ocm.software/v1
  resolvers:
  - repository:
      type: CommonTransportFormat/v1
      filePath: /legacy/archive
    prefix: ocm.software/legacy
- type: transfer.config.ocm.software/v1alpha1
  recursive: -1
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry/v1
      hostname: ghcr.io
    credentials:
    - type: Credentials/v1
      properties:
        username: user
        password: pass
`},
			expectedOutput: `configurations:
- tempFolder: /tmp/custom
  type: filesystem.config.ocm.software/v1alpha1
  workingDirectory: /workspace
- timeout: 45s
  type: http.config.ocm.software/v1alpha1
- resolvers:
  - prefix: ocm.software/legacy
    repository:
      filePath: /legacy/archive
      type: CommonTransportFormat/v1
  type: ocm.config.ocm.software/v1
- resolvers:
  - componentNamePattern: ocm.software/*
    repository:
      filePath: /some/archive
      type: CommonTransportFormat/v1
    versionConstraint: '>=1.0.0'
  type: resolvers.config.ocm.software/v1alpha1
- recursive: -1
  type: transfer.config.ocm.software/v1alpha1
- rules:
  - filename: output.tar
    layerSelectors:
    - matchExpressions:
      - key: layer.index
        operator: In
        values:
        - "0"
      matchProperties:
        layer.mediaType: application/vnd.oci.image.layer.v1.tar+gzip
  type: extract.oci.artifact.ocm.software/v1alpha1
- consumers:
  - credentials:
    - properties:
        password: pass
        username: user
      type: Credentials/v1
    identities:
    - hostname: ghcr.io
      type: OCIRegistry/v1
  type: credentials.config.ocm.software
type: generic.config.ocm.software/v1`,
		},

		{
			name:          "invalid output format",
			args:          []string{"get", "config", "--output=invalid"},
			expectedError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			args := tt.args

			tmp := t.TempDir()
			if len(tt.configsYAML) > 0 {
				for i, configYAML := range tt.configsYAML {
					configFilePath := filepath.Join(tmp, fmt.Sprintf("config%d.yaml", i))
					r.NoError(os.WriteFile(configFilePath, []byte(configYAML), 0o600))
					args = append(args, "--config", configFilePath)
				}
			}

			logs := test.NewJSONLogReader()
			result := new(bytes.Buffer)
			_, err := test.OCM(t, test.WithArgs(args...), test.WithOutput(result), test.WithErrorOutput(logs))

			if tt.expectedError {
				r.Error(err, "expected error but got none")
				return
			}

			r.NoError(err, "failed to run command")

			r.Equal(strings.TrimSpace(tt.expectedOutput), strings.TrimSpace(result.String()))
		})
	}
}

func TestGetOCMConfigForCommand(t *testing.T) {
	t.Run("explicit config flag with non-existent file returns error", func(t *testing.T) {
		r := require.New(t)
		path := filepath.Join(t.TempDir(), "nonexistent", "path", "config.yaml")
		_, err := test.OCM(t, test.WithArgs([]string{"--" + configuration.OCMConfigCommandArgument, path}...))
		r.Error(err, "expected error but got none")
		r.Contains(err.Error(), path)
	})

	t.Run("explicit config flag with existing file succeeds", func(t *testing.T) {
		r := require.New(t)
		cmd, err := test.OCM(t, test.WithArgs([]string{"--" + configuration.OCMConfigCommandArgument, "configuration/testdata/.ocmconfig-1"}...))
		r.NoError(err)
		cfg, err := configuration.GetOCMConfigForCommand(cmd)
		r.NoError(err)
		r.NotNil(cfg)
	})

	t.Run("no config flag uses default discovery", func(t *testing.T) {
		r := require.New(t)
		cmd, err := test.OCM(t)
		r.NoError(err)
		_, err = configuration.GetOCMConfigForCommand(cmd)
		r.Error(err, "expected error but got none")
		r.Contains(err.Error(), "config not found in any known locations, see --help for details on how to supply configuration files")
	})

	t.Run("multiple config flags merges configurations", func(t *testing.T) {
		r := require.New(t)
		cmd, err := test.OCM(t, test.WithArgs([]string{
			"--" + configuration.OCMConfigCommandArgument, "configuration/testdata/.ocmconfig-1",
			"--" + configuration.OCMConfigCommandArgument, "configuration/testdata/.ocmconfig-2",
		}...))
		r.NoError(err)
		cfg, err := configuration.GetOCMConfigForCommand(cmd)
		r.NoError(err)
		// .ocmconfig-1 has 5 configurations, .ocmconfig-2 has 1
		r.Len(cfg.Configurations, 6)
		types := make([]string, 0, len(cfg.Configurations))
		for _, entry := range cfg.Configurations {
			types = append(types, entry.GetType().String())
		}
		r.Equal([]string{
			"credentials.config.ocm.software",
			"attributes.config.ocm.software",
			"credentials.config.ocm.software",
			"credentials.config.ocm.software",
			"uploader.ocm.config.ocm.software",
			"credentials.config.ocm.software",
		}, types, "configurations must be merged in file order, preserving order within files")
	})

	t.Run("config with nested generic configuration ignores the nested entries", func(t *testing.T) {
		r := require.New(t)
		cmd, err := test.OCM(t, test.WithArgs([]string{
			"--" + configuration.OCMConfigCommandArgument, "configuration/testdata/.ocmconfig-nested",
		}...))
		r.NoError(err)
		cfg, err := configuration.GetOCMConfigForCommand(cmd)
		r.NoError(err)
		// .ocmconfig-nested has 1 direct and 3 nested entries; the nested entries are ignored
		r.Len(cfg.Configurations, 1)
		r.Equal("credentials.config.ocm.software", cfg.Configurations[0].GetType().String())
	})
}

// Test_Get_Components covers the new `ocm get components` command: it lists the
// component names of a repository, with no versions and no descriptors.
func Test_Get_Components(t *testing.T) {
	a1 := createTestDescriptor("ocm.software/app-a", "1.0.0")
	a2 := createTestDescriptor("ocm.software/app-a", "2.0.0")
	b1 := createTestDescriptor("ocm.software/app-b", "1.0.0")
	archivePath, err := setupTestRepositoryWithDescriptorLibrary(t, a1, a2, b1)
	require.NoError(t, err)

	t.Run("table lists each component name once, no versions", func(t *testing.T) {
		r := require.New(t)
		out := new(bytes.Buffer)
		_, err := test.OCM(t, test.WithArgs("get", "components", archivePath),
			test.WithOutput(out), test.WithErrorOutput(new(bytes.Buffer)))
		r.NoError(err)
		s := out.String()
		r.Contains(s, "ocm.software/app-a")
		r.Contains(s, "ocm.software/app-b")
		// app-a has two versions, but get components lists it once (no versions).
		r.Equal(1, strings.Count(s, "ocm.software/app-a"))
		r.NotContains(s, "1.0.0")
		r.NotContains(s, "2.0.0")
		r.NotContains(strings.ToUpper(s), "VERSION")
	})

	t.Run("json is a list of component objects", func(t *testing.T) {
		r := require.New(t)
		out := new(bytes.Buffer)
		_, err := test.OCM(t, test.WithArgs("get", "components", archivePath, "-o", "json"),
			test.WithOutput(out), test.WithErrorOutput(new(bytes.Buffer)))
		r.NoError(err)
		var got []map[string]any
		decoder := jsontext.NewDecoder(out)
		r.NoError(json.UnmarshalDecode(decoder, &got))
		r.ElementsMatch([]map[string]any{
			{"component": "ocm.software/app-a"},
			{"component": "ocm.software/app-b"},
		}, got)
	})

	for _, alias := range []string{"component", "comp", "comps", "c"} {
		t.Run("alias "+alias+" routes to get components (names, not versions)", func(t *testing.T) {
			r := require.New(t)
			out := new(bytes.Buffer)
			_, err := test.OCM(t, test.WithArgs("get", alias, archivePath),
				test.WithOutput(out), test.WithErrorOutput(new(bytes.Buffer)))
			r.NoError(err)
			s := out.String()
			r.Contains(s, "ocm.software/app-a")
			// The names table has no VERSION column; get cv's would.
			r.NotContains(strings.ToUpper(s), "VERSION")
		})
	}

	t.Run("a component reference points the user to get cv", func(t *testing.T) {
		r := require.New(t)
		_, err := test.OCM(t, test.WithArgs("get", "components", archivePath+"//ocm.software/app-a:1.0.0"),
			test.WithOutput(new(bytes.Buffer)), test.WithErrorOutput(new(bytes.Buffer)))
		r.Error(err)
		r.Contains(err.Error(), "get cv")
	})

	t.Run("get cv -o name is an invalid value", func(t *testing.T) {
		r := require.New(t)
		_, err := test.OCM(t, test.WithArgs("get", "cv", archivePath, "-o", "name"),
			test.WithOutput(new(bytes.Buffer)), test.WithErrorOutput(new(bytes.Buffer)))
		r.Error(err)
	})

	t.Run("get cv still lists versions for the same reference", func(t *testing.T) {
		r := require.New(t)
		out := new(bytes.Buffer)
		_, err := test.OCM(t, test.WithArgs("get", "cv", archivePath),
			test.WithOutput(out), test.WithErrorOutput(new(bytes.Buffer)))
		r.NoError(err)
		s := out.String()
		// get cv's default listing has the VERSION column and both app-a versions.
		r.Contains(strings.ToUpper(s), "VERSION")
		r.Contains(s, "1.0.0")
		r.Contains(s, "2.0.0")
	})
}
