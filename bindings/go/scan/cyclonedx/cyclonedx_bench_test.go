package cyclonedx_test

import (
	"bytes"
	"strconv"
	"testing"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// vulnsPerComponent is the vulnerability density of the benchmark documents: one
// vulnerability per five components.
const vulnsPerComponent = 0.2

// BenchmarkParseVulnerabilities is benchmark B1. Budget: at least 60 MB/s, and at 100 000
// components at most 4 times the document size in B/op (doc-bytes is that size).
func BenchmarkParseVulnerabilities(b *testing.B) {
	for _, components := range []int{100, 10_000, 100_000} {
		b.Run("components="+strconv.Itoa(components), func(b *testing.B) {
			doc := benchdata.CycloneDX(components, vulnsPerComponent)
			want := benchdata.Vulnerabilities(components, vulnsPerComponent)
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for b.Loop() {
				findings, _, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(doc))
				if err != nil {
					b.Fatal(err)
				}
				if len(findings) < want-want/10 {
					b.Fatalf("got %d findings for %d vulnerabilities", len(findings), want)
				}
			}
			b.ReportMetric(float64(len(doc)), "doc-bytes")
		})
	}
}

// BenchmarkStripVulnerabilities is benchmark B2. Budget: at least 150 MB/s and at most
// 1.2 times the document size in B/op (doc-bytes is that size).
func BenchmarkStripVulnerabilities(b *testing.B) {
	const components = 100_000
	b.Run("components="+strconv.Itoa(components), func(b *testing.B) {
		doc := benchdata.CycloneDX(components, vulnsPerComponent)
		b.SetBytes(int64(len(doc)))
		b.ReportAllocs()
		for b.Loop() {
			stripped, err := cyclonedx.StripVulnerabilities(doc)
			if err != nil {
				b.Fatal(err)
			}
			if len(stripped) == 0 || len(stripped) >= len(doc) {
				b.Fatalf("stripped %d of %d bytes", len(doc)-len(stripped), len(doc))
			}
		}
		b.ReportMetric(float64(len(doc)), "doc-bytes")
	})
}

// BenchmarkParseLicenses tracks the reading of licences out of an inventory, what the
// licence scanner does with every SBOM. It has no budget.
func BenchmarkParseLicenses(b *testing.B) {
	const components = 100_000
	b.Run("components="+strconv.Itoa(components), func(b *testing.B) {
		doc := benchdata.CycloneDX(components, 0)
		b.SetBytes(int64(len(doc)))
		b.ReportAllocs()
		for b.Loop() {
			statements, err := cyclonedx.ParseLicenses(bytes.NewReader(doc))
			if err != nil {
				b.Fatal(err)
			}
			if len(statements) != components {
				b.Fatalf("got %d licence statements for %d components", len(statements), components)
			}
		}
		b.ReportMetric(float64(len(doc)), "doc-bytes")
	})
}
