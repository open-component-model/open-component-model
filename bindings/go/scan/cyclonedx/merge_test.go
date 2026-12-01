package cyclonedx_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

const (
	// mergedName is the name the tests merge under.
	mergedName = "example.org/acme/built:1.0.0"
	// mergedSerial is the serial number of every document merged under mergedName. The
	// SHA-256 of the name starts with 39a999ce be1e 9c0b 2940 727b01ada241; the version
	// makes 9c0b 8c0b and the variant makes 2940 a940.
	mergedSerial = "urn:uuid:39a999ce-be1e-8c0b-a940-727b01ada241"

	// otherName is another name to merge under, otherSerial its serial number.
	otherName   = "example.org/acme/other:1.0.0"
	otherSerial = "urn:uuid:08b61b75-694c-829e-a759-5c6032526e42"

	// serialPattern matches a serial number with a UUID of version 8.
	serialPattern = `^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`
)

// inventory is what the tests read of a CycloneDX document.
type inventory struct {
	BOMFormat    string `json:"bomFormat"`
	SpecVersion  string `json:"specVersion"`
	SerialNumber string `json:"serialNumber"`
	Version      int    `json:"version"`
	Metadata     struct {
		Component jsontext.Value `json:"component"`
	} `json:"metadata"`
	Components   []jsontext.Value `json:"components"`
	Dependencies []struct {
		Ref       string   `json:"ref"`
		DependsOn []string `json:"dependsOn"`
	} `json:"dependencies"`
}

func readInventory(t *testing.T, doc []byte) inventory {
	t.Helper()
	var in inventory
	require.NoError(t, json.Unmarshal(doc, &in))
	return in
}

// memberNames returns the names of the members of the JSON object object, sorted.
func memberNames(t *testing.T, object jsontext.Value) []string {
	t.Helper()
	var members map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(object, &members))
	return slices.Sorted(maps.Keys(members))
}

// componentKey returns what Merge takes two components to be the same by.
func componentKey(t *testing.T, component jsontext.Value) string {
	t.Helper()
	var id struct {
		BOMRef  string `json:"bom-ref"`
		PURL    string `json:"purl"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	require.NoError(t, json.Unmarshal(component, &id))
	switch {
	case id.BOMRef != "":
		return id.BOMRef
	case id.PURL != "":
		return id.PURL
	default:
		return id.Name + "@" + id.Version
	}
}

// orders returns docs in every order.
func orders(docs [][]byte) [][][]byte {
	if len(docs) <= 1 {
		return [][][]byte{slices.Clone(docs)}
	}
	var all [][][]byte
	for i := range docs {
		rest := slices.Delete(slices.Clone(docs), i, i+1)
		for _, order := range orders(rest) {
			all = append(all, slices.Concat([][]byte{docs[i]}, order))
		}
	}
	return all
}

// documents returns docs as the documents to merge.
func documents(docs []string) [][]byte {
	out := make([][]byte, 0, len(docs))
	for _, doc := range docs {
		out = append(out, []byte(doc))
	}
	return out
}

// wantMerged returns the document Merge writes under mergedName for the given
// specVersion, "" for none, and the given components and dependencies, both JSON arrays
// and "" for the empty one.
func wantMerged(specVersion, components, dependencies string) string {
	if components == "" {
		components = "[]"
	}
	if dependencies == "" {
		dependencies = "[]"
	}
	if specVersion != "" {
		specVersion = `"specVersion":"` + specVersion + `",`
	}
	return `{"bomFormat":"CycloneDX","components":` + components + `,"dependencies":` + dependencies +
		`,"metadata":{"component":{"bom-ref":"` + mergedSerial + `","name":"` + mergedName + `","type":"application"}}` +
		`,"serialNumber":"` + mergedSerial + `",` + specVersion + `"version":1}`
}

// TestMerge_RealOutput merges the SBOMs Trivy 0.76.2 writes for the two platforms of one
// image: the packages of the operating system differ by their architecture, the three
// language packages are the same in both.
func TestMerge_RealOutput(t *testing.T) {
	r := require.New(t)
	amd64 := fixture(t, "trivy-built-amd64.cdx.json")
	arm64 := fixture(t, "trivy-built-arm64.cdx.json")
	platforms := [][]byte{amd64, arm64}
	originals := [][]byte{bytes.Clone(amd64), bytes.Clone(arm64)}

	merged, err := cyclonedx.Merge(mergedName, amd64, arm64)
	r.NoError(err)
	r.Equal(originals, platforms, "the input must not be changed")

	// What the two platforms hold, by key.
	wantComponents := map[string]jsontext.Value{}
	wantDependencies := map[string][]string{}
	for _, platform := range platforms {
		in := readInventory(t, platform)
		r.Contains(memberNames(t, platform), "vulnerabilities")
		r.Equal("1.7", in.SpecVersion)
		r.Len(in.Components, 11)
		for _, component := range slices.Concat(in.Components, []jsontext.Value{in.Metadata.Component}) {
			key := componentKey(t, component)
			if other, ok := wantComponents[key]; ok {
				r.JSONEq(string(other), string(component), "the platforms agree on %s", key)
			}
			wantComponents[key] = component
		}
		for _, dependency := range in.Dependencies {
			wantDependencies[dependency.Ref] = append(wantDependencies[dependency.Ref], dependency.DependsOn...)
		}
	}
	// 11 components and the image of each platform; 3 components are in both.
	r.Len(wantComponents, 21)
	r.Len(wantDependencies, 21)

	got := readInventory(t, merged)
	r.Equal("CycloneDX", got.BOMFormat)
	r.Equal("1.7", got.SpecVersion)
	r.Equal(mergedSerial, got.SerialNumber)
	r.Regexp(serialPattern, got.SerialNumber)
	r.Equal(1, got.Version)
	r.JSONEq(`{"bom-ref":"`+mergedSerial+`","name":"`+mergedName+`","type":"application"}`, string(got.Metadata.Component))
	r.Equal(
		[]string{"bomFormat", "components", "dependencies", "metadata", "serialNumber", "specVersion", "version"},
		memberNames(t, merged),
		"vulnerabilities and every other member are dropped",
	)
	var metadata struct {
		Metadata jsontext.Value `json:"metadata"`
	}
	r.NoError(json.Unmarshal(merged, &metadata))
	r.Equal([]string{"component"}, memberNames(t, metadata.Metadata), "the metadata holds the component only")

	r.Len(got.Components, len(wantComponents))
	keys := make([]string, 0, len(got.Components))
	for _, component := range got.Components {
		key := componentKey(t, component)
		keys = append(keys, key)
		r.Contains(wantComponents, key)
		r.JSONEq(string(wantComponents[key]), string(component), "a component keeps all its members")
	}
	r.True(slices.IsSorted(keys), "the components are sorted by key")
	r.Contains(keys, "pkg:npm/lodash@4.17.4")
	r.Contains(keys, "pkg:apk/alpine/musl@1.2.2-r7?arch=x86_64&distro=3.15.0")
	r.Contains(keys, "pkg:apk/alpine/musl@1.2.2-r7?arch=aarch64&distro=3.15.0")

	r.Len(got.Dependencies, len(wantDependencies))
	refs := make([]string, 0, len(got.Dependencies))
	for _, dependency := range got.Dependencies {
		refs = append(refs, dependency.Ref)
		r.Contains(wantDependencies, dependency.Ref)
		r.ElementsMatch(slices.Compact(slices.Sorted(slices.Values(wantDependencies[dependency.Ref]))), dependency.DependsOn)
		r.True(slices.IsSorted(dependency.DependsOn), "dependsOn is sorted")
	}
	r.True(slices.IsSorted(refs), "the dependencies are sorted by ref")

	// The document is an SBOM for the rest of the package.
	licenses, err := cyclonedx.ParseLicenses(bytes.NewReader(merged))
	r.NoError(err)
	r.Len(statements(licenses, "lodash"), 1)
	r.Len(statements(licenses, "musl"), 2, "one per architecture")
	stripped, err := cyclonedx.StripVulnerabilities(merged)
	r.NoError(err)
	r.Equal(string(merged), string(stripped))
	findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(merged))
	r.NoError(err)
	r.Empty(findings)
	r.Zero(skipped)

	// Neither the order nor the vulnerabilities nor the formatting of the input matter.
	swapped, err := cyclonedx.Merge(mergedName, arm64, amd64)
	r.NoError(err)
	r.Equal(string(merged), string(swapped))

	strippedAMD64, err := cyclonedx.StripVulnerabilities(amd64)
	r.NoError(err)
	strippedARM64, err := cyclonedx.StripVulnerabilities(arm64)
	r.NoError(err)
	fromStripped, err := cyclonedx.Merge(mergedName, strippedAMD64, strippedARM64)
	r.NoError(err)
	r.Equal(string(merged), string(fromStripped))

	reformatted := jsontext.Value(bytes.Clone(amd64))
	r.NoError(reformatted.Canonicalize())
	r.NotEqual(string(amd64), string(reformatted))
	fromReformatted, err := cyclonedx.Merge(mergedName, arm64, reformatted)
	r.NoError(err)
	r.Equal(string(merged), string(fromReformatted))
}

// TestMerge_Merged merges what Merge returned.
func TestMerge_Merged(t *testing.T) {
	r := require.New(t)
	amd64 := fixture(t, "trivy-built-amd64.cdx.json")
	arm64 := fixture(t, "trivy-built-arm64.cdx.json")
	merged, err := cyclonedx.Merge(mergedName, amd64, arm64)
	r.NoError(err)

	for name, docs := range map[string][][]byte{
		"alone":            {merged},
		"twice":            {merged, merged},
		"with its sources": {amd64, merged, arm64},
	} {
		again, err := cyclonedx.Merge(mergedName, docs...)
		r.NoError(err, name)
		r.Equal(string(merged), string(again), name)
	}

	// Under another name the document is one more input: what it was about is kept.
	other, err := cyclonedx.Merge(otherName, merged)
	r.NoError(err)
	got := readInventory(t, other)
	r.Equal(otherSerial, got.SerialNumber)
	r.JSONEq(`{"bom-ref":"`+otherSerial+`","name":"`+otherName+`","type":"application"}`, string(got.Metadata.Component))
	r.Len(got.Components, 22)
	index := slices.IndexFunc(got.Components, func(component jsontext.Value) bool {
		return componentKey(t, component) == mergedSerial
	})
	r.GreaterOrEqual(index, 0)
	r.JSONEq(`{"bom-ref":"`+mergedSerial+`","name":"`+mergedName+`","type":"application"}`, string(got.Components[index]))
}

func TestMerge(t *testing.T) {
	tests := []struct {
		name string
		docs []string
		// specVersion, components and dependencies are those of the merged document.
		specVersion  string
		components   string
		dependencies string
	}{
		{
			name: "a component of several documents is kept once, sorted by key",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"b","name":"b"},{"bom-ref":"a","name":"a"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"c","name":"c"},{"bom-ref":"a","name":"a"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a"},{"bom-ref":"a","name":"a"}]}`,
			},
			components: `[{"bom-ref":"a","name":"a"},{"bom-ref":"b","name":"b"},{"bom-ref":"c","name":"c"}]`,
		},
		{
			name: "one document is written in the same form",
			docs: []string{
				`{"bomFormat":"CycloneDX","specVersion":"1.5","components":[{"name":"b","bom-ref":"b"},{"name":"a","bom-ref":"a"}]}`,
			},
			specVersion: "1.5",
			components:  `[{"bom-ref":"a","name":"a"},{"bom-ref":"b","name":"b"}]`,
		},
		{
			name: "a document given twice counts once",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a"}],"dependencies":[{"ref":"a","dependsOn":["b"]}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a"}],"dependencies":[{"ref":"a","dependsOn":["b"]}]}`,
			},
			components:   `[{"bom-ref":"a","name":"a"}]`,
			dependencies: `[{"dependsOn":["b"],"ref":"a"}]`,
		},
		{
			name: "without bom-ref the purl is the key",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"name":"x","version":"1","purl":"pkg:npm/x@1"},{"name":"y","version":"1","purl":"pkg:npm/y@1"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"name":"x","version":"1","purl":"pkg:npm/x@1"},{"name":"x","version":"2","purl":"pkg:npm/x@2"}]}`,
			},
			components: `[{"name":"x","purl":"pkg:npm/x@1","version":"1"},{"name":"x","purl":"pkg:npm/x@2","version":"2"},` +
				`{"name":"y","purl":"pkg:npm/y@1","version":"1"}]`,
		},
		{
			name: "without bom-ref and purl name and version are the key",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"name":"x","version":"1"},{"name":"x","version":"2"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"name":"x","version":"1"},{"name":"x"},{"name":"w","version":"9"}]}`,
			},
			components: `[{"name":"w","version":"9"},{"name":"x"},{"name":"x","version":"1"},{"name":"x","version":"2"}]`,
		},
		{
			name: "the bom-ref is the key, whatever the purl",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"1","name":"x","purl":"pkg:npm/x@1"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"2","name":"x","purl":"pkg:npm/x@1"}]}`,
			},
			components: `[{"bom-ref":"1","name":"x","purl":"pkg:npm/x@1"},{"bom-ref":"2","name":"x","purl":"pkg:npm/x@1"}]`,
		},
		{
			name: "a bom-ref and the purl of a component without bom-ref are one key",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"name":"x","purl":"pkg:npm/x@1"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"pkg:npm/x@1","name":"x"}]}`,
			},
			components: `[{"bom-ref":"pkg:npm/x@1","name":"x"}]`,
		},
		{
			name: "of different components of one key the one that sorts first is kept",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a","properties":[{"name":"layer","value":"2"}]}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a","properties":[{"name":"layer","value":"1"}]}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a","properties":[{"name":"layer","value":"3"}]}]}`,
			},
			components: `[{"bom-ref":"a","name":"a","properties":[{"name":"layer","value":"1"}]}]`,
		},
		{
			// As written the second component sorts first, with sorted members the first.
			name: "components are compared as they are written out, not as they are read",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"name":"a","bom-ref":"a","scope":"optional"}]}`,
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","name":"a","scope":"required"}]}`,
			},
			components: `[{"bom-ref":"a","name":"a","scope":"optional"}]`,
		},
		{
			name: "whitespace, the order of members and escapes make no difference",
			docs: []string{
				"{\n  \"bomFormat\": \"CycloneDX\",\n  \"components\": [\n    {\n      \"name\": \"a\",\n" +
					"      \"bom-ref\": \"a\",\n      \"description\": \"\\u0041\\/b\"\n    }\n  ]\n}\n",
				`{"bomFormat":"CycloneDX","components":[{"bom-ref":"a","description":"A/b","name":"a"}]}`,
				"{\"components\" :\t[ {\"description\":\"A/b\" , \"bom-ref\":\"a\",\"name\":\"a\"} ],\r\n\"bomFormat\":\"CycloneDX\"}",
			},
			components: `[{"bom-ref":"a","description":"A/b","name":"a"}]`,
		},
		{
			name: "a component keeps all its members, numbers as they are written",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":[{"type":"library","bom-ref":"a","name":"a",` +
					`"licenses":[{"license":{"id":"MIT"}}],"properties":[{"name":"z","value":"1"},{"name":"a","value":"2"}],` +
					`"components":[{"name":"inner","bom-ref":"inner"}],"evidence":{"identity":{"confidence":0.50}},` +
					`"size":12345678901234567890}]}`,
			},
			components: `[{"bom-ref":"a","components":[{"bom-ref":"inner","name":"inner"}],` +
				`"evidence":{"identity":{"confidence":0.50}},"licenses":[{"license":{"id":"MIT"}}],"name":"a",` +
				`"properties":[{"name":"z","value":"1"},{"name":"a","value":"2"}],"size":12345678901234567890,"type":"library"}]`,
		},
		{
			name: "metadata.component is one more component, everything else is dropped",
			docs: []string{
				`{"$schema":"http://cyclonedx.org/schema/bom-1.6.schema.json","bomFormat":"CycloneDX","specVersion":"1.6",` +
					`"serialNumber":"urn:uuid:11111111-2222-4333-8444-555555555555","version":7,` +
					`"metadata":{"timestamp":"2026-11-27T13:49:37+00:00","tools":{"components":[{"name":"trivy"}]},` +
					`"component":{"bom-ref":"image-amd64","type":"container","name":"image"}},` +
					`"components":[{"bom-ref":"a","name":"a"}],"services":[{"name":"s"}],"compositions":[],` +
					`"dependencies":[{"ref":"image-amd64","dependsOn":["a"]}],` +
					`"vulnerabilities":[{"id":"CVE-2026-0001","affects":[{"ref":"a"}]}]}`,
				`{"bomFormat":"CycloneDX","specVersion":"1.6",` +
					`"metadata":{"component":{"bom-ref":"image-arm64","type":"container","name":"image"}},` +
					`"components":[{"bom-ref":"a","name":"a"}],"dependencies":[{"ref":"image-arm64","dependsOn":["a"]}]}`,
			},
			specVersion: "1.6",
			components: `[{"bom-ref":"a","name":"a"},{"bom-ref":"image-amd64","name":"image","type":"container"},` +
				`{"bom-ref":"image-arm64","name":"image","type":"container"}]`,
			dependencies: `[{"dependsOn":["a"],"ref":"image-amd64"},{"dependsOn":["a"],"ref":"image-arm64"}]`,
		},
		{
			name: "metadata.component and a component of the same key are one",
			docs: []string{
				`{"bomFormat":"CycloneDX","metadata":{"component":{"bom-ref":"image","name":"image"}},` +
					`"components":[{"bom-ref":"image","name":"image"}]}`,
			},
			components: `[{"bom-ref":"image","name":"image"}]`,
		},
		{
			name: "null is nothing",
			docs: []string{
				`{"bomFormat":"CycloneDX","components":null,"metadata":null,"dependencies":null}`,
				`{"bomFormat":"CycloneDX","metadata":{"component":null}}`,
				`{"bomFormat":"CycloneDX","dependencies":[null]}`,
			},
		},
		{
			name: "the entries of one ref are merged, sorted and each once",
			docs: []string{
				`{"bomFormat":"CycloneDX","dependencies":[{"ref":"b"},{"ref":"a","dependsOn":["c","b"]}]}`,
				`{"bomFormat":"CycloneDX","dependencies":[{"ref":"a","dependsOn":["d","b","d"]},{"ref":"c","dependsOn":[]}]}`,
				`{"bomFormat":"CycloneDX","dependencies":[{"ref":"a","dependsOn":null},{"ref":"a","dependsOn":["a2"]}]}`,
			},
			dependencies: `[{"dependsOn":["a2","b","c","d"],"ref":"a"},{"dependsOn":[],"ref":"b"},{"dependsOn":[],"ref":"c"}]`,
		},
		{
			name: "provides is merged too, other members and entries without ref are dropped",
			docs: []string{
				`{"bomFormat":"CycloneDX","dependencies":[{"ref":"a","provides":["y"],"note":1},{"dependsOn":["x"]}]}`,
				`{"bomFormat":"CycloneDX","dependencies":[{"ref":"a","provides":["x","y"],"dependsOn":["z"]},{"ref":"","dependsOn":["x"]}]}`,
			},
			dependencies: `[{"dependsOn":["z"],"provides":["x","y"],"ref":"a"}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			want := wantMerged(tt.specVersion, tt.components, tt.dependencies)

			for _, docs := range orders(documents(tt.docs)) {
				originals := make([][]byte, 0, len(docs))
				for _, doc := range docs {
					originals = append(originals, bytes.Clone(doc))
				}

				merged, err := cyclonedx.Merge(mergedName, docs...)
				r.NoError(err)
				r.Equal(want, string(merged))
				r.Equal(originals, docs, "the input must not be changed")

				again, err := cyclonedx.Merge(mergedName, merged)
				r.NoError(err)
				r.Equal(want, string(again), "a merged document is merged into itself")

				_, err = cyclonedx.ParseLicenses(bytes.NewReader(merged))
				r.NoError(err)
			}
		})
	}
}

func TestMerge_SpecVersion(t *testing.T) {
	tests := []struct {
		name string
		// members are the specVersion members of the documents, "" for none.
		members []string
		want    string
	}{
		{name: "the higher one", members: []string{`"specVersion":"1.4"`, `"specVersion":"1.6"`}, want: "1.6"},
		{name: "numbers are compared, not text", members: []string{`"specVersion":"1.10"`, `"specVersion":"1.7"`}, want: "1.10"},
		{name: "the first number counts most", members: []string{`"specVersion":"1.10"`, `"specVersion":"2.0"`}, want: "2.0"},
		{name: "one more number is higher", members: []string{`"specVersion":"1.6.1"`, `"specVersion":"1.6"`}, want: "1.6.1"},
		{name: "one document", members: []string{`"specVersion":"1.6"`}, want: "1.6"},
		{name: "the same in all", members: []string{`"specVersion":"1.7"`, `"specVersion":"1.7"`}, want: "1.7"},
		{name: "written as numbers", members: []string{`"specVersion":"01.06"`}, want: "1.6"},
		{name: "a missing one counts lowest", members: []string{``, `"specVersion":"1.2"`}, want: "1.2"},
		{
			name: "a garbled one counts lowest",
			members: []string{
				`"specVersion":"1.x"`, `"specVersion":"latest"`, `"specVersion":""`, `"specVersion":"1."`, `"specVersion":".1"`,
				`"specVersion":"-1.9"`, `"specVersion":"+1.9"`, `"specVersion":" 1.9"`, `"specVersion":1.9`, `"specVersion":null`,
				`"specVersion":["1.9"]`, `"specVersion":"1.3"`,
			},
			want: "1.3",
		},
		{name: "none", members: []string{``, `"specVersion":"draft"`}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			docs := make([][]byte, 0, len(tt.members))
			for _, member := range tt.members {
				if member != "" {
					member = "," + member
				}
				docs = append(docs, []byte(`{"bomFormat":"CycloneDX"`+member+`}`))
			}
			want := wantMerged(tt.want, "", "")

			merged, err := cyclonedx.Merge(mergedName, docs...)
			r.NoError(err)
			r.Equal(want, string(merged))

			slices.Reverse(docs)
			merged, err = cyclonedx.Merge(mergedName, docs...)
			r.NoError(err)
			r.Equal(want, string(merged))
		})
	}
}

func TestMerge_SerialNumber(t *testing.T) {
	r := require.New(t)
	one := []byte(`{"bomFormat":"CycloneDX","serialNumber":"urn:uuid:11111111-2222-4333-8444-555555555555","components":[{"name":"a"}]}`)
	another := []byte(`{"bomFormat":"CycloneDX","components":[{"name":"b"}]}`)

	serial := func(name string, docs ...[]byte) string {
		merged, err := cyclonedx.Merge(name, docs...)
		r.NoError(err)
		got := readInventory(t, merged)
		r.Regexp(serialPattern, got.SerialNumber)
		r.JSONEq(`{"bom-ref":"`+got.SerialNumber+`","name":"`+name+`","type":"application"}`, string(got.Metadata.Component))
		return got.SerialNumber
	}

	r.Equal(mergedSerial, serial(mergedName, one), "the serial number comes from the name")
	r.Equal(mergedSerial, serial(mergedName, another), "and from nothing else")
	r.Equal(mergedSerial, serial(mergedName, one, another))
	r.Equal(otherSerial, serial(otherName, one))
}

func TestMerge_Errors(t *testing.T) {
	const valid = `{"bomFormat":"CycloneDX","components":[{"name":"a"}]}`

	tests := []struct {
		name string
		docs []string
		// notCycloneDX tells whether the error matches ErrNotCycloneDX.
		notCycloneDX bool
		wantErr      string
	}{
		{name: "no documents", docs: nil, wantErr: "there is none"},
		{
			name:         "an SPDX document",
			docs:         []string{valid, `{"spdxVersion":"SPDX-2.3","SPDXID":"SPDXRef-DOCUMENT","name":"image","packages":[{"name":"a"}]}`},
			notCycloneDX: true,
			wantErr:      `document 1: not a cyclonedx document: bomFormat is ""`,
		},
		{
			name:         "another bomFormat",
			docs:         []string{`{"bomFormat":"SPDX","components":[]}`, valid},
			notCycloneDX: true,
			wantErr:      `document 0: not a cyclonedx document: bomFormat is "SPDX"`,
		},
		{name: "a bomFormat that is no string", docs: []string{`{"bomFormat":1}`}, notCycloneDX: true, wantErr: "document 0: "},
		{name: "an empty object", docs: []string{valid, valid, `{}`}, notCycloneDX: true, wantErr: "document 2: "},
		{name: "an array", docs: []string{`[]`}, wantErr: "document 0: failed to read cyclonedx document: not a JSON object"},
		{name: "a string", docs: []string{valid, `"CycloneDX"`}, wantErr: "document 1: failed to read cyclonedx document: not a JSON object"},
		{name: "empty input", docs: []string{``}, wantErr: "document 0: failed to read cyclonedx document: "},
		{name: "broken JSON", docs: []string{valid, `{"bomFormat":"CycloneDX","components":[{"name":"a"}`}, wantErr: "document 1: failed to read cyclonedx components: "},
		{name: "a broken component", docs: []string{`{"bomFormat":"CycloneDX","components":[{"name":"a",}]}`}, wantErr: "document 0: failed to read cyclonedx components: "},
		{name: "truncated", docs: []string{`{"bomFormat":"CycloneDX"`}, wantErr: "document 0: failed to read cyclonedx document: "},
		{name: "data after the document", docs: []string{valid + `{}`}, wantErr: "document 0: failed to read cyclonedx document: unexpected data after the document"},
		{name: "a member twice", docs: []string{`{"bomFormat":"CycloneDX","components":[],"components":[]}`}, wantErr: "document 0: failed to read cyclonedx document: "},
		{name: "components that are no array", docs: []string{`{"bomFormat":"CycloneDX","components":{}}`}, wantErr: "failed to read cyclonedx components: expected an array, got {"},
		{name: "a component that is no object", docs: []string{`{"bomFormat":"CycloneDX","components":["a"]}`}, wantErr: "failed to read cyclonedx components: expected an object, got string"},
		{name: "a component that is null", docs: []string{`{"bomFormat":"CycloneDX","components":[null]}`}, wantErr: "failed to read cyclonedx components: expected an object, got null"},
		{name: "a bom-ref that is no string", docs: []string{`{"bomFormat":"CycloneDX","components":[{"bom-ref":1}]}`}, wantErr: "failed to read cyclonedx components: "},
		{name: "metadata that is no object", docs: []string{`{"bomFormat":"CycloneDX","metadata":[]}`}, wantErr: "failed to read cyclonedx metadata: expected an object, got ["},
		{name: "a metadata.component that is no object", docs: []string{`{"bomFormat":"CycloneDX","metadata":{"component":"image"}}`}, wantErr: "failed to read cyclonedx metadata: expected an object, got string"},
		{name: "dependencies that are no array", docs: []string{`{"bomFormat":"CycloneDX","dependencies":{}}`}, wantErr: "failed to read cyclonedx dependencies: expected an array, got {"},
		{name: "a dependency that is no object", docs: []string{`{"bomFormat":"CycloneDX","dependencies":["a"]}`}, wantErr: "failed to read cyclonedx dependencies: "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			merged, err := cyclonedx.Merge(mergedName, documents(tt.docs)...)
			r.Error(err)
			r.Nil(merged)
			r.ErrorContains(err, tt.wantErr)
			if tt.notCycloneDX {
				r.ErrorIs(err, cyclonedx.ErrNotCycloneDX)
			} else {
				r.NotErrorIs(err, cyclonedx.ErrNotCycloneDX)
			}
		})
	}
}
