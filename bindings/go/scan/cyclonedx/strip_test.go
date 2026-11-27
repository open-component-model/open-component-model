package cyclonedx_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

func TestStripVulnerabilities_RealOutput(t *testing.T) {
	for _, name := range []string{
		"handcrafted.cdx.json",
		"trivy-alpine-3.15.0-amd64.cdx.json",
		"trivy-postgres-13.22-alpine-arm64.cdx.json",
		"grype-alpine-3.15.0-amd64.cdx.json",
		"grype-built-amd64.cdx.json",
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			doc := fixture(t, name)
			original := bytes.Clone(doc)

			stripped, err := cyclonedx.StripVulnerabilities(doc)
			r.NoError(err)
			r.Equal(original, doc, "the input must not be changed")

			var before, after map[string]jsontext.Value
			r.NoError(json.Unmarshal(doc, &before))
			r.NoError(json.Unmarshal(stripped, &after))

			r.Contains(before, "vulnerabilities")
			r.NotContains(after, "vulnerabilities")
			r.Contains(after, "components")
			delete(before, "vulnerabilities")
			r.Equal(before, after, "every other member must be kept byte for byte")

			findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(stripped))
			r.NoError(err)
			r.Empty(findings)
			r.Zero(skipped)

			again, err := cyclonedx.StripVulnerabilities(stripped)
			r.NoError(err)
			r.Equal(stripped, again)
		})
	}
}

func TestStripVulnerabilities(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{
			name: "last member",
			doc:  `{"components":[{"name":"a"}],"vulnerabilities":[{"id":"CVE-1"}]}`,
			want: `{"components":[{"name":"a"}]}`,
		},
		{
			name: "first member",
			doc:  `{"vulnerabilities":[{"id":"CVE-1"}],"components":[{"name":"a"}]}`,
			want: `{"components":[{"name":"a"}]}`,
		},
		{
			name: "middle member",
			doc:  `{"bomFormat":"CycloneDX","vulnerabilities":[{"id":"CVE-1"}],"components":[]}`,
			want: `{"bomFormat":"CycloneDX","components":[]}`,
		},
		{
			name: "only member",
			doc:  `{"vulnerabilities":[]}`,
			want: `{}`,
		},
		{
			name: "last member, indented",
			doc:  "{\n  \"components\": [],\n  \"vulnerabilities\": [\n    {\n      \"id\": \"CVE-1\"\n    }\n  ]\n}\n",
			want: "{\n  \"components\": []\n}\n",
		},
		{
			name: "first member, indented",
			doc:  "{\n  \"vulnerabilities\": [] ,\n  \"components\": []\n}\n",
			want: "{\n  \"components\": []\n}\n",
		},
		{
			name: "only member, indented",
			doc:  "{\n  \"vulnerabilities\": []\n}",
			want: "{\n}",
		},
		{
			name: "a value of any kind is removed",
			doc:  `{"vulnerabilities":null,"version":1}`,
			want: `{"version":1}`,
		},
		{
			name: "only the top-level member is removed",
			doc:  `{"components":[{"name":"vulnerabilities","vulnerabilities":[1,2],"note":"\"vulnerabilities\": []"}],"vulnerabilities":[]}`,
			want: `{"components":[{"name":"vulnerabilities","vulnerabilities":[1,2],"note":"\"vulnerabilities\": []"}]}`,
		},
		{
			name: "a comma inside the first value is not mistaken for the separator",
			doc:  `{"vulnerabilities":[1,2,{"a":"b,c"}],"components":[1,2]}`,
			want: `{"components":[1,2]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			stripped, err := cyclonedx.StripVulnerabilities([]byte(tt.doc))
			r.NoError(err)
			r.Equal(tt.want, string(stripped))
		})
	}
}

func TestStripVulnerabilities_NothingToStrip(t *testing.T) {
	r := require.New(t)

	doc := []byte(`{"bomFormat":"CycloneDX","components":[]}`)
	stripped, err := cyclonedx.StripVulnerabilities(doc)
	r.NoError(err)
	r.Equal(string(doc), string(stripped))
	r.Same(&doc[0], &stripped[0], "a document without vulnerabilities is not copied")
}

func TestStripVulnerabilities_Errors(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{name: "empty input", doc: ``, wantErr: "failed to read cyclonedx document"},
		{name: "not an object", doc: `["vulnerabilities"]`, wantErr: "not a JSON object"},
		{name: "truncated", doc: `{"vulnerabilities":[`, wantErr: "failed to read cyclonedx document"},
		{name: "invalid after the vulnerabilities", doc: `{"vulnerabilities":[],"components":[}`, wantErr: "failed to read cyclonedx document"},
		{name: "data after the document", doc: `{"vulnerabilities":[]}{}`, wantErr: "unexpected data after the document"},
		{name: "duplicate member", doc: `{"vulnerabilities":[],"vulnerabilities":[]}`, wantErr: "failed to read cyclonedx document"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			stripped, err := cyclonedx.StripVulnerabilities([]byte(tt.doc))
			r.ErrorContains(err, tt.wantErr)
			r.Nil(stripped)
		})
	}
}
