package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strconv"
	"testing"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// uploadSize is the size of the content part of benchmark B6.
const uploadSize = 1 << 30

// BenchmarkScanUpload is benchmark B6: one content part streamed from a Client through
// the handler into its upload directory, over HTTP/1.1 (the only protocol a scanner
// client speaks) and over cleartext HTTP/2 (which the handler serves to other clients).
//
// Budget (HTTP/1.1): at least 300 MB/s, at most 8 MiB allocated per upload whatever its size.
func BenchmarkScanUpload(b *testing.B) {
	size := int64(uploadSize)
	if testing.Short() {
		size = 64 << 20
	}
	for _, protocol := range []string{"http1", "h2c"} {
		b.Run("proto="+protocol, func(b *testing.B) {
			scanner := &sizeScanner{}
			server := httptest.NewUnstartedServer(NewHandler(scanner, 1, b.TempDir()))
			server.Config.Protocols = serverProtocols()
			server.Start()
			b.Cleanup(server.Close)

			client, err := NewClient(server.URL, &http.Client{Transport: benchTransport(protocol)})
			if err != nil {
				b.Fatal(err)
			}
			request := scan.Request{
				Resource: scan.Resource{Name: "image", Type: "ociImage"},
				Target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{
					Content: generatedBlob(size),
				}}},
			}

			b.SetBytes(size)
			b.ReportAllocs()
			for b.Loop() {
				report, _, err := client.Scan(b.Context(), request)
				if err != nil {
					b.Fatal(err)
				}
				if got := report.Details["size"]; got != strconv.FormatInt(size, 10) {
					b.Fatalf("the scanner saw %s bytes, want %d", got, size)
				}
			}
		})
	}
}

// serverProtocols are the protocols a scanner service serves.
func serverProtocols() *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	return protocols
}

// benchTransport returns a transport that speaks exactly one protocol and opens one
// connection per request, as the scanner client of the service does.
func benchTransport(protocol string) *http.Transport {
	protocols := new(http.Protocols)
	switch protocol {
	case "http1":
		protocols.SetHTTP1(true)
	case "h2c":
		protocols.SetUnencryptedHTTP2(true)
	default:
		panic("unknown protocol " + protocol)
	}
	return &http.Transport{Protocols: protocols, DisableKeepAlives: true}
}

// sizeScanner reports the size of the first part it is given.
type sizeScanner struct{}

func (*sizeScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{Name: "size", Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, nil
}

func (*sizeScanner) Scan(_ context.Context, req scan.Request) (*scan.Report, error) {
	sized, ok := req.Target.Parts[0].Content.(blob.SizeAware)
	if !ok {
		return nil, errors.New("content has no size")
	}
	now := time.Now()
	return &scan.Report{
		Target:     req.Target.Kind,
		Results:    []scan.PlatformResult{{}},
		Details:    map[string]string{"size": strconv.FormatInt(sized.Size(), 10)},
		StartedAt:  now,
		FinishedAt: now,
	}, nil
}

// generatedBlob is a blob of size bytes that holds none of them: every read repeats one
// pseudo-random block.
func generatedBlob(size int64) blob.ReadOnlyBlob {
	block := make([]byte, 1<<20)
	state := uint64(1)
	for i := range block {
		state = state*6364136223846793005 + 1442695040888963407
		block[i] = byte(state >> 56)
	}
	return blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
		return io.NopCloser(io.LimitReader(&repeatReader{block: block}, size)), nil
	})
}

type repeatReader struct {
	block  []byte
	offset int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	n := copy(p, r.block[r.offset:])
	r.offset = (r.offset + n) % len(r.block)
	return n, nil
}

// BenchmarkReportDownload measures what the client needs to take a large report: four
// platforms, each with the SBOM of 10 000 components and its vulnerabilities. The
// report is served ready-made, so everything measured is the client's response handling.
func BenchmarkReportDownload(b *testing.B) {
	payload := largeReport(b)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	b.Cleanup(server.Close)
	client, err := NewClient(server.URL, &http.Client{Transport: benchTransport("http1")})
	if err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	var peak uint64
	for b.Loop() {
		peak = max(peak, peakHeap(func() {
			report, _, err := client.Poll(b.Context(), "scan")
			if err != nil {
				b.Fatal(err)
			}
			if len(report.Results) != 4 || len(report.Results[3].Vulnerabilities) == 0 {
				b.Fatal("the report is incomplete")
			}
		}))
	}
	b.ReportMetric(float64(peak)/(1<<20), "peak-heap-MiB")
	b.ReportMetric(float64(len(payload))/(1<<20), "report-MiB")
}

// largeReport returns the JSON of a report with four platforms.
func largeReport(tb testing.TB) []byte {
	tb.Helper()
	document := benchdata.CycloneDX(10_000, 0.2)
	vulnerabilities, _, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(document))
	if err != nil {
		tb.Fatal(err)
	}
	inventory, err := cyclonedx.StripVulnerabilities(document)
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Now()
	report := &scan.Report{Target: scan.TargetKindOCILayout, DBUpdatedAt: now, StartedAt: now, FinishedAt: now}
	for _, platform := range []string{"linux/amd64", "linux/arm64", "linux/ppc64le", "linux/s390x"} {
		report.Results = append(report.Results, scan.PlatformResult{
			Platform:        platform,
			Vulnerabilities: vulnerabilities,
			SBOM:            &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: inventory},
		})
	}
	wireReport, err := toWireReport(report)
	if err != nil {
		tb.Fatal(err)
	}
	payload, err := plugins.MarshalJSON(wireReport)
	if err != nil {
		tb.Fatal(err)
	}
	return payload
}

// peakHeap returns by how much the heap grew at most while fn ran. The heap is sampled,
// and it holds garbage until the collector has run, as the memory of the process does.
func peakHeap(fn func()) uint64 {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	read := func() uint64 {
		metrics.Read(sample)
		return sample[0].Value.Uint64()
	}
	runtime.GC()
	base, peak := read(), uint64(0)

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(100 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				peak = max(peak, read())
			}
		}
	}()
	fn()
	close(stop)
	<-stopped
	if peak < base {
		return 0
	}
	return peak - base
}
