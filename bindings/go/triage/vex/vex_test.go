package vex_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

const digest = "sha256:402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856"

// foreign is an OpenVEX document as its issuers write them: products that are images
// with packages in them, an image as a whole, and a package of its own.
const foreign = `{
  "@context": "https://openvex.dev/ns/v0.2.0",
  "@id": "https://example.org/vex/2026-001",
  "author": "Example Inc. Security",
  "role": "Document Creator",
  "timestamp": "2026-11-01T12:00:00Z",
  "last_updated": "2026-11-02T12:00:00Z",
  "version": 2,
  "tooling": "vexctl",
  "statements": [
    {
      "@id": "https://example.org/vex/2026-001#1",
      "vulnerability": {"@id": "https://nvd.nist.gov/vuln/detail/CVE-2024-0001", "name": "CVE-2024-0001", "aliases": ["GHSA-aaaa-bbbb-cccc"]},
      "timestamp": "2026-10-30T09:00:00+01:00",
      "products": [
        {"@id": "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856?repository_url=ghcr.io/example/app",
         "subcomponents": [
           {"@id": "pkg:apk/alpine/openssl@3.0.1"},
           {"identifiers": {"purl": "pkg:generic/busybox@1.36.0"}}
         ]},
        {"@id": "pkg:oci/other@sha256%3A0000000000000000000000000000000000000000000000000000000000000000",
         "subcomponents": [{"@id": "pkg:apk/alpine/musl@1.2.4"}]}
      ],
      "status": "not_affected",
      "justification": "vulnerable_code_not_in_execute_path",
      "impact_statement": "The handshake code is not linked."
    },
    {
      "vulnerability": {"name": "CVE-2024-0002"},
      "products": [{"@id": "https://example.org/images/app", "hashes": {"sha-256": "402FA523B96591D4450ACE90E32D9F779FCFD938903E1C5BF9D3701860B8F856"}}],
      "status": "fixed",
      "status_notes": "Rebuilt with zlib 1.3."
    },
    {
      "vulnerability": {"name": "CVE-2024-0003"},
      "products": [{"@id": "pkg:golang/golang.org/x/net@v0.20.0"}],
      "status": "not_affected",
      "justification": "vulnerable_code_not_present"
    },
    {
      "vulnerability": {"name": "CVE-2024-0004"},
      "products": [{"@id": "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856"}],
      "status": "affected",
      "action_statement": "Update to 1.3."
    },
    {
      "vulnerability": {"name": "CVE-2024-0005"},
      "products": [{"@id": "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856"}],
      "status": "under_investigation"
    }
  ]
}`

func resource() scan.Resource {
	return scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0",
		Name: "app", Version: "1.0.0", Type: "ociImage", Digest: digest,
	}
}

func defaultPolicy(t *testing.T) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	return policy
}

func readForeign(t *testing.T) *vex.Document {
	t.Helper()
	document, err := vex.Read(strings.NewReader(foreign))
	require.NoError(t, err)
	return document
}

func vulnerability(pkg, version, purl, cve string, aliases ...any) triage.Finding {
	data := map[string]any{"package_name": pkg, "package_version": version, "cve": cve, "aliases": aliases, "purl": nil, "cvss_score": 7.5}
	if purl != "" {
		data["purl"] = purl
	}
	return triage.Finding{Type: scan.FindingTypeVulnerability, Data: data}
}

func TestReadOpenVEX(t *testing.T) {
	document := readForeign(t)
	assert.Equal(t, vex.Context, document.Context)
	assert.Equal(t, "https://example.org/vex/2026-001", document.ID)
	assert.Equal(t, "Example Inc. Security", document.Author)
	assert.Equal(t, "Document Creator", document.Role)
	assert.Equal(t, time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), document.Timestamp)
	assert.Equal(t, 2, document.Version)
	require.Len(t, document.Statements, 5)

	first := document.Statements[0]
	assert.Equal(t, vex.Vulnerability{ID: "https://nvd.nist.gov/vuln/detail/CVE-2024-0001", Name: "CVE-2024-0001", Aliases: []string{"GHSA-aaaa-bbbb-cccc"}}, first.Vulnerability)
	assert.Equal(t, vex.StatusNotAffected, first.Status)
	assert.Equal(t, triage.JustificationVulnerableCodeNotInExecutePath, first.Justification)
	assert.True(t, first.Timestamp.Equal(time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)))
	require.Len(t, first.Products, 2)
	assert.Len(t, first.Products[0].Subcomponents, 2)
	assert.Equal(t, map[string]string{"sha-256": "402FA523B96591D4450ACE90E32D9F779FCFD938903E1C5BF9D3701860B8F856"}, document.Statements[1].Products[0].Hashes)

	// The document is one the specification accepts, and is written as it was read.
	require.NoError(t, document.Validate())
	var out bytes.Buffer
	require.NoError(t, document.Write(&out))
	again, err := vex.Read(bytes.NewReader(out.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, document, again)
	assert.NotContains(t, out.String(), `"version": 0`, "a statement without a version has none")
}

func TestReadRefuses(t *testing.T) {
	statement := func(members string) string {
		return `{"@context": "https://openvex.dev/ns/v0.2.0", "@id": "a", "author": "a", "timestamp": "2026-11-01T12:00:00Z", "version": 1,
			"statements": [{` + members + `}]}`
	}
	tests := []struct {
		name, doc, wantErr string
		notVEX             bool
	}{
		{name: "rescorings", doc: `{"rescorings": []}`, wantErr: "neither an OpenVEX nor a CycloneDX document", notVEX: true},
		{name: "a list of rescorings", doc: `[{"finding_type": "finding/vulnerability"}]`, wantErr: "not a JSON object", notVEX: true},
		{name: "YAML", doc: "- finding_type: finding/vulnerability\n", wantErr: "not a JSON object", notVEX: true},
		{name: "YAML in braces", doc: "{rescorings: []}", wantErr: "neither an OpenVEX nor a CycloneDX document", notVEX: true},
		{name: "another context", doc: `{"@context": "https://www.w3.org/ns/activitystreams"}`, wantErr: "neither an OpenVEX", notVEX: true},
		{name: "nothing", doc: ``, wantErr: "not a JSON object", notVEX: true},
		{name: "an older OpenVEX", doc: `{"@context": "https://openvex.dev/ns", "statements": []}`, wantErr: `its @context is "https://openvex.dev/ns", supported is "https://openvex.dev/ns/v0.2.0"`},
		{name: "a status VEX does not have", doc: statement(`"vulnerability": {"name": "CVE-1"}, "status": "wontfix"`), wantErr: `statements[0]: unknown status "wontfix"`},
		{name: "a justification VEX does not have", doc: statement(`"vulnerability": {"name": "CVE-1"}, "status": "not_affected", "justification": "code_not_reachable"`), wantErr: `statements[0]: unknown justification "code_not_reachable"`},
		{name: "no vulnerability", doc: statement(`"status": "fixed"`), wantErr: "statements[0]: the statement names no vulnerability"},
		{name: "a timestamp that is none", doc: statement(`"vulnerability": {"name": "CVE-1"}, "status": "fixed", "timestamp": "yesterday"`), wantErr: "failed to decode the OpenVEX document"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := vex.Read(strings.NewReader(tt.doc))
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, tt.notVEX, errors.Is(err, vex.ErrNotVEX))
		})
	}
}

func TestValidate(t *testing.T) {
	valid := func() *vex.Document {
		return &vex.Document{
			Context: vex.Context, ID: "https://example.org/vex/1", Author: "Example", Timestamp: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Version: 1,
			Statements: []vex.Statement{{
				Vulnerability: vex.Vulnerability{Name: "CVE-1"},
				Products:      []vex.Product{{Component: vex.Component{ID: "pkg:generic/a@1"}}},
				Status:        vex.StatusNotAffected, Justification: triage.JustificationComponentNotPresent,
			}},
		}
	}
	tests := []struct {
		name    string
		change  func(*vex.Document)
		wantErr string
	}{
		{name: "valid", change: func(*vex.Document) {}},
		{name: "no statements", change: func(d *vex.Document) { d.Statements = nil }},
		{name: "an impact statement in place of the justification", change: func(d *vex.Document) {
			d.Statements[0].Justification, d.Statements[0].ImpactStatement = "", "not there"
		}},
		{name: "no context", change: func(d *vex.Document) { d.Context = "" }, wantErr: `the @context is ""`},
		{name: "no id", change: func(d *vex.Document) { d.ID = "" }, wantErr: "the document has no @id"},
		{name: "no author", change: func(d *vex.Document) { d.Author = "" }, wantErr: "the document has no author"},
		{name: "no timestamp", change: func(d *vex.Document) { d.Timestamp = time.Time{} }, wantErr: "the document has no timestamp"},
		{name: "no version", change: func(d *vex.Document) { d.Version = 0 }, wantErr: "the version is 0, must be at least 1"},
		{
			name: "not affected, and no reason", change: func(d *vex.Document) { d.Statements[0].Justification = "" },
			wantErr: "statements[0]: a statement that says not_affected needs a justification or an impact statement",
		},
		{
			name: "affected, and nothing to do", change: func(d *vex.Document) { d.Statements[0].Status, d.Statements[0].Justification = vex.StatusAffected, "" },
			wantErr: "statements[0]: a statement that says affected needs an action statement",
		},
		{
			name: "a justification for what is fixed", change: func(d *vex.Document) { d.Statements[0].Status = vex.StatusFixed },
			wantErr: "a justification belongs to a statement that says not_affected, this one says fixed",
		},
		{name: "no product", change: func(d *vex.Document) { d.Statements[0].Products = nil }, wantErr: "statements[0]: the statement names no product"},
		{name: "a product identified by nothing", change: func(d *vex.Document) { d.Statements[0].Products[0].ID = "" }, wantErr: "products[0] is identified by nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			document := valid()
			tt.change(document)
			var out bytes.Buffer
			err := document.Write(&out)
			if tt.wantErr == "" {
				require.NoError(t, document.Validate())
				require.NoError(t, err)
				assert.Contains(t, out.String(), `"statements": [`)
				return
			}
			require.ErrorContains(t, document.Validate(), tt.wantErr)
			require.ErrorContains(t, err, "invalid OpenVEX document: ")
			assert.Zero(t, out.Len())
		})
	}
}

func TestProducts(t *testing.T) {
	image := resource()
	assert.Equal(t, "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856", vex.ProductID(image))
	assert.Equal(t, vex.Product{Component: vex.Component{
		ID:          vex.ProductID(image),
		Identifiers: map[string]string{"purl": vex.ProductID(image)},
		Hashes:      map[string]string{"sha-256": strings.TrimPrefix(digest, "sha256:")},
	}}, vex.ProductFor(image))

	blob := scan.Resource{Name: "My Data", Version: "1.0+build", Type: "blob", Digest: "sha512:abcdef"}
	assert.Equal(t, "pkg:generic/My%20Data@1.0%2Bbuild?checksum=sha512:abcdef", vex.ProductID(blob))
	assert.Equal(t, map[string]string{"sha-512": "abcdef"}, vex.ProductFor(blob).Hashes)
	plain := scan.Resource{Name: "chart", Version: "2.0.0", Type: "helmChart"}
	assert.Equal(t, "pkg:generic/chart@2.0.0", vex.ProductID(plain))
	assert.Nil(t, vex.ProductFor(plain).Hashes)
	// An image whose digest is not known cannot be named as one.
	undigested := scan.Resource{Name: "app", Version: "1.0.0", Type: "ociImage"}
	assert.Equal(t, "pkg:generic/app@1.0.0", vex.ProductID(undigested))

	assert.Equal(t, vex.Component{ID: "pkg:apk/alpine/zlib@1.2.13", Identifiers: map[string]string{"purl": "pkg:apk/alpine/zlib@1.2.13"}},
		vex.PackageComponent("zlib", "1.2.13", "pkg:apk/alpine/zlib@1.2.13"))
	assert.Equal(t, "pkg:generic/github.com%2Ffoo%2Fbar@v1.0.0", vex.PackageComponent("github.com/foo/bar", "v1.0.0", "").ID)
	assert.Equal(t, "pkg:generic/zlib", vex.PackageComponent("zlib", "", "").ID)

	matches := func(p vex.Product, r scan.Resource) bool { return p.Matches(r) }
	product := func(id string) vex.Product { return vex.Product{Component: vex.Component{ID: id}} }
	tests := []struct {
		name    string
		product vex.Product
		of      scan.Resource
		want    bool
	}{
		{name: "what the resource is named as", product: vex.ProductFor(image), of: image, want: true},
		{
			name:    "the digest in an OCI package URL, whatever the name and the qualifiers",
			product: product("pkg:oci/other-name@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856?repository_url=ghcr.io/x&tag=1"), of: image, want: true,
		},
		{name: "the digest as a hash", product: vex.Product{Component: vex.Component{ID: "urn:x", Hashes: map[string]string{"sha-256": strings.ToUpper(strings.TrimPrefix(digest, "sha256:"))}}}, of: image, want: true},
		{name: "the digest as a checksum", product: product("pkg:generic/anything@1?checksum=sha1:00,sha512:abcdef"), of: blob, want: true},
		{name: "the purl identifier counts like the id", product: vex.Product{Component: vex.Component{Identifiers: map[string]string{"purl": "pkg:generic/chart@2.0.0"}}}, of: plain, want: true},
		{name: "another digest", product: product("pkg:oci/app@sha256%3A0000"), of: image},
		{name: "the name of the image alone", product: product("pkg:oci/app?tag=1.0.0"), of: image},
		{name: "an id that is no package URL", product: product("https://example.org/app"), of: image},
		{name: "a resource without digest is not what has one", product: vex.ProductFor(image), of: undigested},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, matches(tt.product, tt.of))
		})
	}
}

// TestRescoringsFor: statements become rescorings of the findings they are about.
func TestRescoringsFor(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	document := readForeign(t)
	image := resource()
	findings := []triage.Finding{
		vulnerability("openssl", "3.0.1", "pkg:apk/alpine/openssl@3.0.1?arch=x86_64", "CVE-2024-0001"),
		vulnerability("libssl3", "3.0.1", "pkg:apk/alpine/libssl3@3.0.1", "CVE-2024-0001"), // another package
		vulnerability("busybox", "1.36.0", "", "GHSA-aaaa-bbbb-cccc", "CVE-2024-0001"),     // known by an alias, and by its name
		vulnerability("musl", "1.2.4", "pkg:apk/alpine/musl@1.2.4", "CVE-2024-0001"),       // named for another image
		vulnerability("zlib", "1.2.13", "pkg:apk/alpine/zlib@1.2.13", "CVE-2024-0002"),     // the image as a whole
		vulnerability("minizip", "1.2.13", "", "CVE-2024-0002"),
		vulnerability("golang.org/x/net", "v0.20.0", "pkg:golang/golang.org/x/net@v0.20.0", "CVE-2024-0003"), // a package on its own
		vulnerability("golang.org/x/net", "v0.19.0", "pkg:golang/golang.org/x/net@v0.19.0", "CVE-2024-0003"), // another version of it
		vulnerability("zlib", "1.2.13", "pkg:apk/alpine/zlib@1.2.13", "CVE-2024-0004"),                       // affected
		vulnerability("zlib", "1.2.13", "pkg:apk/alpine/zlib@1.2.13", "CVE-2024-0005"),                       // under investigation
		{Type: scan.FindingTypeLicense, Data: map[string]any{"package_name": "zlib", "license": map[string]any{"name": "Zlib"}}},
	}
	scope := triage.ScopeFor(image, triage.ScopeArtefact)
	rescorings, skipped, err := document.RescoringsFor(findings, vex.Conversion{Policy: policy, Scope: scope, Resource: &image})
	r.NoError(err)
	r.Empty(skipped)

	type summary struct {
		key           string
		ids           []string
		justification triage.Justification
		comment       string
	}
	var got []summary
	for _, rescoring := range rescorings {
		r.Equal(scan.FindingTypeVulnerability, rescoring.FindingType)
		r.Equal("NONE", rescoring.Severity, "the categorisation of value 0 of the policy")
		r.Equal(scope, rescoring.Scope, "the scope is the caller's")
		r.Equal([]string{"vex"}, rescoring.MatchingRules)
		r.Empty(rescoring.ID)
		r.Nil(rescoring.DueDate)
		got = append(got, summary{rescoring.Subject.Keys[0], rescoring.Subject.IDs, rescoring.Justification, rescoring.Comment})
	}
	r.Equal([]summary{
		{
			"pkg:apk/alpine/openssl",
			[]string{"CVE-2024-0001"},
			triage.JustificationVulnerableCodeNotInExecutePath,
			"VEX not_affected: The handshake code is not linked. (Example Inc. Security)",
		},
		{
			"busybox",
			[]string{"GHSA-aaaa-bbbb-cccc", "CVE-2024-0001"},
			triage.JustificationVulnerableCodeNotInExecutePath,
			"VEX not_affected: The handshake code is not linked. (Example Inc. Security)",
		},
		// Fixed in the image: every package the vulnerability was found in. What is
		// fixed needs no justification.
		{"pkg:apk/alpine/zlib", []string{"CVE-2024-0002"}, "", "VEX fixed: Rebuilt with zlib 1.3. (Example Inc. Security)"},
		{"minizip", []string{"CVE-2024-0002"}, "", "VEX fixed: Rebuilt with zlib 1.3. (Example Inc. Security)"},
		// A statement about a package applies where the package is, in the version it names.
		{"pkg:golang/golang.org/x/net", []string{"CVE-2024-0003"}, triage.JustificationVulnerableCodeNotPresent, "VEX not_affected (Example Inc. Security)"},
	}, got)
	r.True(rescorings[0].CreatedAt.Equal(time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)), "when the statement was made")
	r.Equal(document.Timestamp, rescorings[2].CreatedAt, "a statement without a time is as old as its document")

	// The rescorings do what the statements say.
	assessment, reported, err := policy.Assess(image, findings[0], rescorings, nil, time.Now())
	r.NoError(err)
	r.True(reported)
	r.Equal("NONE", assessment.EffectiveSeverity)
	r.Equal(triage.JustificationVulnerableCodeNotInExecutePath, assessment.Justification)
	assessment, _, err = policy.Assess(image, findings[1], rescorings, nil, time.Now())
	r.NoError(err)
	r.Equal("HIGH", assessment.EffectiveSeverity, "the statement names openssl, not libssl3")

	// For another artifact only the statement about a package is left.
	other := resource()
	other.Digest = "sha256:" + strings.Repeat("1", 64)
	rescorings, _, err = document.RescoringsFor(findings, vex.Conversion{Policy: policy, Resource: &other})
	r.NoError(err)
	r.Len(rescorings, 1)
	r.Equal("pkg:golang/golang.org/x/net", rescorings[0].Subject.Keys[0])
	r.Equal(triage.RescoringScope{}, rescorings[0].Scope, "no scope was given: the caller sets one")

	// Without a resource every statement is taken, whatever artifact it names.
	rescorings, _, err = document.RescoringsFor(findings, vex.Conversion{Policy: policy})
	r.NoError(err)
	r.Len(rescorings, 6, "musl as well")

	rescorings, skipped, err = document.RescoringsFor(nil, vex.Conversion{Policy: policy, Resource: &image})
	r.NoError(err)
	r.Empty(rescorings, "no findings, nothing to rescore")
	r.Empty(skipped)
}

// TestRescorings: statements taken as they are written.
func TestRescorings(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	document := readForeign(t)
	image := resource()

	rescorings, skipped, err := document.Rescorings(vex.Conversion{Policy: policy, Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}, Resource: &image})
	r.NoError(err)
	var subjects []triage.Subject
	for _, rescoring := range rescorings {
		subjects = append(subjects, rescoring.Subject)
		r.Equal(triage.ScopeGlobal, rescoring.Scope.Scope)
		r.Equal("NONE", rescoring.Severity)
	}
	r.Equal([]triage.Subject{
		{Keys: []string{"pkg:apk/alpine/openssl"}, IDs: []string{"CVE-2024-0001", "GHSA-aaaa-bbbb-cccc"}},
		// A generic package URL names a package that is known by its name.
		{Keys: []string{"busybox"}, IDs: []string{"CVE-2024-0001", "GHSA-aaaa-bbbb-cccc"}},
		{Keys: []string{"pkg:golang/golang.org/x/net"}, IDs: []string{"CVE-2024-0003"}},
	}, subjects)
	// "Fixed in the image" names no package: no rescoring can say "every package".
	r.Equal([]vex.Skipped{{
		Statement: 1, Vulnerability: "CVE-2024-0002",
		Reason: "the statement is about a product as a whole and names no package: it can only be applied to the findings of a resource",
	}}, skipped)

	// Without a resource the statements about every artifact are taken.
	rescorings, _, err = document.Rescorings(vex.Conversion{Policy: policy})
	r.NoError(err)
	r.Len(rescorings, 4, "musl in the other image as well")

	// What identifies a package must be a package URL.
	odd := &vex.Document{Timestamp: time.Now(), Statements: []vex.Statement{{
		Vulnerability: vex.Vulnerability{Name: "CVE-1"}, Status: vex.StatusFixed,
		Products: []vex.Product{{Component: vex.Component{ID: "urn:app"}, Subcomponents: []vex.Component{
			{Identifiers: map[string]string{"cpe23": "cpe:2.3:a:openssl:openssl:3.0.1:*:*:*:*:*:*:*"}}, {ID: "pkg:apk/alpine/zlib@1.2.13"},
		}}},
	}, {
		// The products may come from what a statement is embedded in.
		Vulnerability: vex.Vulnerability{Name: "CVE-2"}, Status: vex.StatusFixed,
	}}}
	rescorings, skipped, err = odd.Rescorings(vex.Conversion{Policy: policy})
	r.NoError(err)
	r.Len(rescorings, 1)
	r.Equal("VEX fixed", rescorings[0].Comment, "nobody to name")
	r.Len(skipped, 2)
	r.Equal("products[0].subcomponents[0]: only a package URL identifies a package", skipped[0].Reason)
	r.Equal(1, skipped[1].Statement)
}

func TestRescoringsNeedAPolicyThatCanSayNone(t *testing.T) {
	document := readForeign(t)
	_, _, err := document.Rescorings(vex.Conversion{})
	require.ErrorContains(t, err, "the triage policy has no configuration for finding/vulnerability")

	// A policy that is loaded always has a categorisation of value 0; one that is put
	// together by hand may not.
	policy := triage.Policy{Findings: []triage.FindingConfig{{
		Type:            scan.FindingTypeVulnerability,
		Categorisations: []triage.Categorisation{{ID: "LOW", Value: 1}},
	}}}
	_, _, err = document.RescoringsFor(nil, vex.Conversion{Policy: policy})
	require.ErrorIs(t, err, triage.ErrUnknownCategorisation)
	require.ErrorContains(t, err, "finding/vulnerability has none of value 0")
}

// TestCycloneDXAnalysisMapping: every VEX status and justification has an analysis that
// is read back as itself.
func TestCycloneDXAnalysisMapping(t *testing.T) {
	type analysis struct{ state, justification string }
	want := map[triage.Justification]analysis{
		"":                                      {"not_affected", ""},
		triage.JustificationComponentNotPresent: {"false_positive", ""},
		triage.JustificationVulnerableCodeNotPresent:                    {"not_affected", "code_not_present"},
		triage.JustificationVulnerableCodeNotInExecutePath:              {"not_affected", "code_not_reachable"},
		triage.JustificationVulnerableCodeCannotBeControlledByAdversary: {"not_affected", "requires_environment"},
		triage.JustificationInlineMitigationsAlreadyExist:               {"not_affected", "protected_by_mitigating_control"},
	}
	require.Len(t, want, len(triage.Justifications())+1)
	for justification, expected := range want {
		state, cdx := vex.CycloneDXAnalysis(vex.StatusNotAffected, justification)
		assert.Equal(t, expected, analysis{state: state, justification: cdx}, justification)
		status, back, ok := vex.FromCycloneDXAnalysis(state, cdx)
		assert.True(t, ok)
		assert.Equal(t, vex.StatusNotAffected, status)
		assert.Equal(t, justification, back)
	}
	for status, state := range map[vex.Status]string{
		vex.StatusAffected: "exploitable", vex.StatusFixed: "resolved", vex.StatusUnderInvestigation: "in_triage",
	} {
		written, cdx := vex.CycloneDXAnalysis(status, triage.JustificationComponentNotPresent)
		assert.Equal(t, state, written)
		assert.Empty(t, cdx, "a justification belongs to what is not affected")
		back, justification, ok := vex.FromCycloneDXAnalysis(state, "code_not_present")
		assert.True(t, ok)
		assert.Equal(t, status, back)
		assert.Empty(t, justification)
	}

	// CycloneDX knows more reasons than VEX.
	for cdx, justification := range map[string]triage.Justification{
		"requires_configuration": triage.JustificationVulnerableCodeCannotBeControlledByAdversary,
		"requires_dependency":    triage.JustificationVulnerableCodeCannotBeControlledByAdversary,
		"protected_by_compiler":  triage.JustificationInlineMitigationsAlreadyExist,
		"protected_at_runtime":   triage.JustificationInlineMitigationsAlreadyExist,
		"protected_at_perimeter": triage.JustificationInlineMitigationsAlreadyExist,
		"something_else":         "",
	} {
		_, got, ok := vex.FromCycloneDXAnalysis("not_affected", cdx)
		assert.True(t, ok)
		assert.Equal(t, justification, got, cdx)
	}
	status, _, ok := vex.FromCycloneDXAnalysis("resolved_with_pedigree", "")
	assert.True(t, ok)
	assert.Equal(t, vex.StatusFixed, status)
	_, _, ok = vex.FromCycloneDXAnalysis("", "")
	assert.False(t, ok)
	_, _, ok = vex.FromCycloneDXAnalysis("wontfix", "")
	assert.False(t, ok)
	state, _ := vex.CycloneDXAnalysis("wontfix", "")
	assert.Empty(t, state)
}

// cycloneDXVEX is a CycloneDX document with analyses, as tools that keep a triage state
// export it: an image, its packages, and what was concluded about them.
const cycloneDXVEX = `{
  "bomFormat": "CycloneDX", "specVersion": "1.5", "version": 3,
  "serialNumber": "urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79",
  "metadata": {"timestamp": "2026-11-05T10:00:00Z",
    "component": {"bom-ref": "app", "type": "container", "name": "app", "version": "1.0.0",
                  "purl": "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856"}},
  "components": [
    {"bom-ref": "openssl", "type": "library", "name": "openssl", "version": "3.0.1", "purl": "pkg:apk/alpine/openssl@3.0.1"},
    {"bom-ref": "zlib", "type": "library", "name": "zlib", "version": "1.2.13"},
    {"bom-ref": "unversioned", "type": "library", "name": "busybox"}
  ],
  "vulnerabilities": [
    {"id": "CVE-2024-0001", "references": [{"id": "GHSA-aaaa-bbbb-cccc", "source": {"name": "GITHUB"}}],
     "analysis": {"state": "not_affected", "justification": "protected_at_perimeter", "detail": "Only reachable behind the gateway.",
                  "firstIssued": "2026-10-01T00:00:00Z", "lastUpdated": "2026-10-20T00:00:00Z"},
     "affects": [{"ref": "openssl"}, {"ref": "unversioned"}]},
    {"id": "CVE-2024-0002", "ratings": [{"severity": "high"}],
     "analysis": {"state": "false_positive", "detail": "another zlib"}, "affects": [{"ref": "zlib"}]},
    {"id": "CVE-2024-0003", "analysis": {"state": "resolved", "detail": "patched downstream"}, "affects": [{"ref": "zlib"}]},
    {"id": "CVE-2024-0004", "analysis": {"state": "exploitable", "response": ["update"], "detail": "update to 1.3"}, "affects": [{"ref": "zlib"}]},
    {"id": "CVE-2024-0005", "analysis": {"state": "in_triage"}, "affects": [{"ref": "zlib"}]},
    {"id": "CVE-2024-0006", "ratings": [{"severity": "low"}], "affects": [{"ref": "zlib"}]},
    {"id": "CVE-2024-0007", "analysis": {"state": "unheard_of"}, "affects": [{"ref": "zlib"}]}
  ]
}`

func TestReadCycloneDX(t *testing.T) {
	r := require.New(t)
	document, err := vex.Read(strings.NewReader(cycloneDXVEX))
	r.NoError(err)
	r.Equal(vex.Context, document.Context)
	r.Equal("urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79", document.ID)
	r.Equal(time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC), document.Timestamp)
	r.Equal(3, document.Version)
	r.Len(document.Statements, 6, "one per analysed vulnerability and component; none without an analysis, or with a state that is none")

	app := vex.Component{
		ID:          "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856",
		Identifiers: map[string]string{"purl": "pkg:oci/app@sha256%3A402fa523b96591d4450ace90e32d9f779fcfd938903e1c5bf9d3701860b8f856"},
	}
	first := document.Statements[0]
	r.Equal(vex.Vulnerability{Name: "CVE-2024-0001", Aliases: []string{"GHSA-aaaa-bbbb-cccc"}}, first.Vulnerability)
	r.Equal(vex.StatusNotAffected, first.Status)
	r.Equal(triage.JustificationInlineMitigationsAlreadyExist, first.Justification)
	r.Equal("Only reachable behind the gateway.", first.ImpactStatement)
	r.Equal(time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), first.Timestamp)
	r.Equal([]vex.Product{{Component: app, Subcomponents: []vex.Component{vex.PackageComponent("openssl", "3.0.1", "pkg:apk/alpine/openssl@3.0.1")}}}, first.Products)
	// A component without version and package URL is a package known by its name.
	r.Equal("pkg:generic/busybox", document.Statements[1].Products[0].Subcomponents[0].ID)

	falsePositive, resolved, exploitable, inTriage := document.Statements[2], document.Statements[3], document.Statements[4], document.Statements[5]
	r.Equal(vex.StatusNotAffected, falsePositive.Status)
	r.Equal(triage.JustificationComponentNotPresent, falsePositive.Justification)
	r.Equal("pkg:generic/zlib@1.2.13", falsePositive.Products[0].Subcomponents[0].ID)
	r.True(falsePositive.Timestamp.IsZero())
	r.Equal(vex.StatusFixed, resolved.Status)
	r.Equal("patched downstream", resolved.StatusNotes)
	r.Equal(vex.StatusAffected, exploitable.Status)
	r.Equal("update to 1.3", exploitable.ActionStatement)
	r.Equal(vex.StatusUnderInvestigation, inTriage.Status)

	// The statements are about the image the document is about.
	image := resource()
	findings := []triage.Finding{
		vulnerability("openssl", "3.0.1", "pkg:apk/alpine/openssl@3.0.1", "CVE-2024-0001"),
		vulnerability("busybox", "1.36.0", "", "CVE-2024-0001"),
		vulnerability("zlib", "1.2.13", "", "CVE-2024-0002"),
		vulnerability("zlib", "1.2.13", "", "CVE-2024-0003"),
		vulnerability("zlib", "1.2.13", "", "CVE-2024-0004"),
		vulnerability("zlib", "1.2.12", "", "CVE-2024-0002"), // another version
	}
	rescorings, skipped, err := document.RescoringsFor(findings, vex.Conversion{Policy: defaultPolicy(t), Resource: &image})
	r.NoError(err)
	r.Empty(skipped)
	r.Len(rescorings, 4)
	r.Equal("VEX not_affected: Only reachable behind the gateway. (CycloneDX document)", rescorings[0].Comment)
	r.Equal(triage.JustificationInlineMitigationsAlreadyExist, rescorings[0].Justification)
	r.Equal([]string{"busybox"}, rescorings[1].Subject.Keys)
	r.Equal(triage.JustificationComponentNotPresent, rescorings[2].Justification)
	r.Equal([]string{"CVE-2024-0003"}, rescorings[3].Subject.IDs)

	other := resource()
	other.Digest = "sha256:" + strings.Repeat("2", 64)
	rescorings, _, err = document.RescoringsFor(findings, vex.Conversion{Policy: defaultPolicy(t), Resource: &other})
	r.NoError(err)
	r.Empty(rescorings)
}

func TestReadCycloneDXWithoutAProduct(t *testing.T) {
	// Nothing the components are part of: each is the product itself, and its statement
	// applies wherever the package is.
	document, err := vex.Read(strings.NewReader(`{
		"bomFormat": "CycloneDX", "specVersion": "1.6",
		"components": [{"bom-ref": "a", "name": "openssl", "version": "3.0.1", "purl": "pkg:apk/alpine/openssl@3.0.1"}],
		"vulnerabilities": [{"id": "CVE-1", "analysis": {"state": "not_affected", "justification": "code_not_present"}, "affects": [{"ref": "a"}]}]
	}`))
	require.NoError(t, err)
	require.Len(t, document.Statements, 1)
	assert.Equal(t, []vex.Product{{Component: vex.PackageComponent("openssl", "3.0.1", "pkg:apk/alpine/openssl@3.0.1")}}, document.Statements[0].Products)
	image := resource()
	rescorings, _, err := document.Rescorings(vex.Conversion{Policy: defaultPolicy(t), Resource: &image})
	require.NoError(t, err)
	require.Len(t, rescorings, 1)
	assert.Equal(t, triage.JustificationVulnerableCodeNotPresent, rescorings[0].Justification)

	// A VEX that refers to the components of another document cannot be read.
	_, err = vex.Read(strings.NewReader(`{
		"bomFormat": "CycloneDX", "specVersion": "1.6",
		"vulnerabilities": [{"id": "CVE-1", "analysis": {"state": "not_affected"},
			"affects": [{"ref": "urn:cdx:3e671687-395b-41f5-a30f-a58921a69b79/1#pkg:apk/alpine/openssl@3.0.1"}]}]
	}`))
	require.ErrorContains(t, err, "which is no component of the document")
	require.NotErrorIs(t, err, vex.ErrNotVEX)

	_, err = vex.FromCycloneDX([]byte(`{"@context": "https://openvex.dev/ns/v0.2.0"}`))
	require.ErrorIs(t, err, vex.ErrNotVEX)
}
