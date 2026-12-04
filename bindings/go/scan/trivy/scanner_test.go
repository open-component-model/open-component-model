package trivy

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
	trivyv1alpha1 "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

var resource = scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage"}

// layout returns a generated OCI layout as tar: an image index with one image per
// platform (linux/amd64, linux/arm64, ...) and one attestation manifest.
func layout(tb testing.TB, platforms int) (blob.ReadOnlyBlob, benchdata.Layout) {
	tb.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, platforms, 0)
	require.NoError(tb, err)
	return direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType)), description
}

// scanFlags are the arguments of every scan run between the subcommand and its input.
func scanFlags(timeout, cacheDir string) []string {
	return []string{
		"--format", "cyclonedx", "--scanners", "vuln", "--skip-db-update", "--skip-java-db-update",
		"--cache-backend", "memory", "--quiet", "--skip-version-check", "--disable-telemetry",
		"--timeout", timeout, "--cache-dir", cacheDir,
	}
}

func TestConformance(t *testing.T) {
	f := useFake(t)
	fixtures := scantest.NewFixtures(t)
	// The fake takes a file for a program by its executable bit alone, as the real tool
	// does before it reads it.
	fixtures.Executable = direct.NewFromBytes([]byte("\x7fELF"))
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		return f.ready()
	}, fixtures)
}

// TestConformanceOfAScannerThatFetches: the contract holds for a scanner that fetches
// content itself, and what it finds by reference is what it finds in the content.
func TestConformanceOfAScannerThatFetches(t *testing.T) {
	f := useFake(t)
	fetcher := fetch.New(fetch.WithPlainHTTP(func(string) bool { return true }))
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		return f.ready(WithFetcher(fetcher))
	}, scantest.NewFixtures(t))
}

func TestScanOCILayoutRunsTrivyOncePerImage(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	content, description := layout(t, 2)
	r.Equal("linux/amd64", description.Images[0].Platform)
	r.Equal("linux/arm64", description.Images[1].Platform)
	r.Len(description.Attestations, 1)

	before := time.Now()
	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
	})
	r.NoError(err)

	// Two images, two runs of "trivy image": none for the attestation manifest, and
	// nothing else is run during a scan.
	runs := f.runs()
	r.Len(runs, 2)
	for _, run := range runs {
		r.Equal("image", run[0])
		r.Equal(scanFlags("10m0s", f.cacheDir), run[1:len(run)-2])
		r.Equal("--input", run[len(run)-2])
		r.Equal(runs[0][len(run)-1], run[len(run)-1], "the images share the unpacked layout")
		r.True(filepath.IsAbs(run[len(run)-1]))
	}

	r.Equal(scan.TargetKindOCILayout, report.Target)
	r.Equal(fakeBuilt, report.DBUpdatedAt.UTC())
	r.False(report.StartedAt.Before(before))
	r.False(report.FinishedAt.Before(report.StartedAt))

	r.Len(report.Results, 2)
	inventoried := 0
	for i, result := range report.Results {
		// Platform and digest are those of the index descriptor.
		r.Equal(description.Images[i].Platform, result.Platform)
		r.Equal(description.Images[i].Digest, result.Digest)

		// The inventory of the image is its SBOM: CycloneDX without vulnerabilities.
		r.NotNil(result.SBOM)
		r.Equal(scan.SBOMFormatCycloneDX, result.SBOM.Format)
		var sbom map[string]any
		r.NoError(json.Unmarshal(result.SBOM.Document, &sbom))
		r.Equal("CycloneDX", sbom["bomFormat"])
		r.NotContains(sbom, "vulnerabilities")
		components, ok := sbom["components"].([]any)
		r.True(ok)
		r.NotEmpty(components)
		inventoried += len(components)

		for _, vulnerability := range result.Vulnerabilities {
			r.Contains(vulnerability.PackageName, description.Images[i].Digest[7:15], "the findings of an image are its own")
			r.NotEmpty(vulnerability.PackageVersion)
			r.Regexp(`^CVE-2026-\d{4}$`, vulnerability.CVE)
			r.Equal("pkg:apk/alpine/"+vulnerability.PackageName+"@"+vulnerability.PackageVersion, vulnerability.PURL)
			r.NotNil(vulnerability.CVSSScore)
			r.InDelta(7.5, *vulnerability.CVSSScore, 0)
			r.Equal("HIGH", vulnerability.Severity)
			r.Equal("nvd", vulnerability.RatingSource)
			r.Equal("AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", vulnerability.CVSSVector)
		}
	}
	r.NotEmpty(append(report.Results[0].Vulnerabilities, report.Results[1].Vulnerabilities...))
	// One vulnerability per image has no rating at all and is counted, not reported; the
	// components of the two inventories are counted together.
	r.Equal(map[string]string{
		scan.DetailUnratedVulnerabilities: "2",
		clitool.DetailComponents:          strconv.Itoa(inventoried),
	}, report.Details)
	f.requireEmptyTemp()
}

func TestScanSBOMRunsTrivyOncePerDocument(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	fixtures := scantest.NewFixtures(t)

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: fixtures.SBOMParts},
	})
	r.NoError(err)

	runs := f.runs()
	r.Len(runs, 2)
	for i, run := range runs {
		r.Equal("sbom", run[0])
		r.Equal(scanFlags("10m0s", f.cacheDir), run[1:len(run)-1])
		r.Equal(".json", filepath.Ext(run[len(run)-1]))
		r.NotEqual(runs[(i+1)%2][len(run)-1], run[len(run)-1], "every document is a file of its own")
	}

	r.Equal(scan.TargetKindSBOM, report.Target)
	r.Len(report.Results, 2)
	for i, result := range report.Results {
		r.Equal(fixtures.SBOMParts[i].Platform, result.Platform, "results are in part order")
		r.Empty(result.Digest)
		r.Nil(result.SBOM, "the result of an sbom has no sbom: the target is one")
		r.NotEmpty(result.Vulnerabilities)
	}
	f.requireEmptyTemp()
}

func TestScanArchiveAndFileRunTrivyRootfs(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	require.NoError(t, writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "bin/app", Mode: 0o755, Size: 3}))
	_, err := writer.Write([]byte("app"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	tests := []struct {
		kind    scan.TargetKind
		content blob.ReadOnlyBlob
		isDir   bool
	}{
		{kind: scan.TargetKindArchive, content: direct.NewFromBytes(archive.Bytes(), direct.WithMediaType("application/x-tar")), isDir: true},
		{kind: scan.TargetKindFile, content: direct.NewFromBytes([]byte("an executable"))},
	}
	for _, tc := range tests {
		t.Run(string(tc.kind), func(t *testing.T) {
			r := require.New(t)
			f := useFake(t)
			// The fake fails unless its input is there, so the run log is enough.
			scanner := f.ready(WithTimeout(90 * time.Second))

			report, err := scanner.Scan(t.Context(), scan.Request{
				Resource: resource,
				Target:   scan.Target{Kind: tc.kind, Parts: []scan.Part{{Content: tc.content}}},
			})
			r.NoError(err)

			runs := f.runs()
			r.Len(runs, 1)
			r.Equal("rootfs", runs[0][0])
			r.Equal(scanFlags("1m30s", f.cacheDir), runs[0][1:len(runs[0])-1])

			r.Len(report.Results, 1)
			r.Empty(report.Results[0].Platform)
			r.NotNil(report.Results[0].SBOM)
			want := "example.org/file"
			if tc.isDir {
				want = "example.org/dir"
			}
			r.Contains(string(report.Results[0].SBOM.Document), want)
			r.Equal("1", report.Details[clitool.DetailComponents])
			f.requireEmptyTemp()
		})
	}
}

// A scan that succeeds without having found anything to look at says so: its inventory
// has no components, and the details of the report count them.
func TestAScanOfContentWithoutComponentsSaysSo(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	t.Setenv(fakeOutput, `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[]}`)

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("no program"))}}},
	})
	r.NoError(err)
	r.Len(report.Results, 1)
	r.NotNil(report.Results[0].SBOM)
	r.Equal(map[string]string{clitool.DetailComponents: "0"}, report.Details)

	// An SBOM that is matched is the caller's inventory: nothing is counted.
	report, err = scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	r.NoError(err)
	r.Nil(report.Details)
}

func TestAFailingUnitFailsTheScan(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	content, _ := layout(t, 3)
	t.Setenv(fakeFail, "image")

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
	})
	r.Nil(report, "there are no partial reports")
	var toolError *scan.ToolError
	r.ErrorAs(err, &toolError)
	r.Contains(toolError.Stderr, "FATAL\tfake failure of: image --format cyclonedx")
	r.ErrorContains(err, "trivy image (linux/amd64)")
	r.Len(f.runs(), 1, "the scan ends with the first failure")
	f.requireEmptyTemp()
}

func TestOutputThatIsNoCycloneDXFailsTheScan(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	t.Setenv(fakeOutput, "2026-01-01T00:00:00Z\tWARN\tsomething on the wrong stream")

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
	})
	r.Nil(report)
	r.ErrorContains(err, "trivy sbom: output for sbom linux/amd64")
	r.Len(f.runs(), 1)
	f.requireEmptyTemp()
}

func TestARunOverTheTimeoutIsKilled(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready(WithTimeout(200 * time.Millisecond))
	t.Setenv(fakeSleep, "sbom:1m")

	started := time.Now()
	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
	})
	r.Nil(report)
	r.ErrorIs(err, context.DeadlineExceeded)
	var toolError *scan.ToolError
	r.ErrorAs(err, &toolError)
	r.Less(time.Since(started), 30*time.Second)
	// Trivy is told the same timeout: its own default would end long scans early.
	r.Equal(scanFlags("200ms", f.cacheDir), f.runs()[0][1:len(f.runs()[0])-1])
	f.requireEmptyTemp()
}

func TestScanRefusesWhatItCannotScan(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: "container", Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("x"))}}},
	})
	require.Nil(t, report)
	require.ErrorIs(t, err, scan.ErrUnsupported)
	require.Empty(t, f.runs())
}

func TestCapabilities(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()

	for range 100 {
		capabilities, err := scanner.Capabilities(t.Context())
		r.NoError(err)
		r.Equal(scan.Capabilities{
			Name:          "trivy",
			Version:       fakeVersion,
			DBUpdatedAt:   fakeBuilt,
			FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability},
			ResourceTypes: []string{"blob", "directoryTree", "executable", "ociArtifact", "ociImage", "sbom"},
			TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
		}, capabilities)
	}
	// The scanner service asks before every scan: the answer must not cost a process.
	r.Empty(f.runs(), "Capabilities runs no command")
}

func TestNotReadyWithoutBothDatabases(t *testing.T) {
	sbom := scan.Request{Resource: resource, Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{
		MediaType: repository.MediaTypeCycloneDXJSON,
		Content:   direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX"}`)),
	}}}}

	requireNotReady := func(t *testing.T, scanner *Scanner, reason string) {
		t.Helper()
		_, err := scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		require.ErrorContains(t, err, reason)
		report, err := scanner.Scan(t.Context(), sbom)
		require.Nil(t, report)
		require.ErrorIs(t, err, ErrNotReady)
	}

	t.Run("before the databases were looked at", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt, time.Now())
		requireNotReady(t, New(f.options()...), "have not been loaded yet")
		require.Empty(t, f.runs())
	})

	t.Run("without any database", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		err := scanner.LoadDB(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		requireNotReady(t, scanner, "there is no vulnerability database in "+f.cacheDir)
		require.Len(t, f.runs(), 1)
		require.Equal(t, []string{"--version", "--format", "json", "--cache-dir", f.cacheDir}, f.runs()[0])
	})

	t.Run("without the Java index database", func(t *testing.T) {
		f := useFake(t)
		require.NoError(t, writeFakeDB(f.cacheDir, "db", "trivy.db", fakeBuilt, time.Now()))
		scanner := New(f.options()...)
		require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNotReady)
		requireNotReady(t, scanner, "there is no Java index database in "+f.cacheDir)
	})

	t.Run("ready once both are there", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNotReady)
		f.seed(fakeBuilt, time.Now())
		require.NoError(t, scanner.LoadDB(t.Context()))
		_, err := scanner.Scan(t.Context(), sbom)
		require.NoError(t, err)
	})
}

func TestEveryRunOfTrivyIsASpan(t *testing.T) {
	r := require.New(t)
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	f := useFake(t)
	scanner := f.ready()
	content, description := layout(t, 2)
	ctx, parent := otel.Tracer("test").Start(t.Context(), "POST /v1/scans")
	_, err := scanner.Scan(ctx, scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
	})
	r.NoError(err)

	t.Setenv(fakeFail, "sbom")
	_, err = scanner.Scan(ctx, scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	r.Error(err)
	parent.End()

	spans := exporter.GetSpans()
	r.Len(spans, 4)
	for i, want := range []struct {
		subcommand, platform string
		failed               bool
	}{
		{subcommand: "image", platform: description.Images[0].Platform},
		{subcommand: "image", platform: description.Images[1].Platform},
		{subcommand: "sbom", platform: "linux/amd64", failed: true},
	} {
		span := spans[i]
		r.Equal("trivy.scan", span.Name)
		r.Equal(scan.TracerName, span.InstrumentationScope.Name)
		r.Equal(parent.SpanContext().SpanID(), span.Parent.SpanID())
		r.ElementsMatch([]attribute.KeyValue{
			attribute.String("trivy.subcommand", want.subcommand),
			attribute.String("scan.platform", want.platform),
		}, span.Attributes)
		if want.failed {
			r.Equal(codes.Error, span.Status.Code)
			r.Len(span.Events, 1, "the error is recorded")
		} else {
			r.Equal(codes.Unset, span.Status.Code)
		}
	}
}

func TestWithConfig(t *testing.T) {
	r := require.New(t)
	scanner := New(WithTempDir("/tmp/x"), WithConfig(&trivyv1alpha1.Config{
		Binary:            "/usr/local/bin/trivy",
		CacheDir:          "/var/cache/trivy",
		DBRepository:      "registry.example.org/trivy-db:2",
		JavaDBRepository:  "registry.example.org/trivy-java-db:1",
		ScanTimeout:       typesv1.NewDuration(3 * time.Minute),
		DBRefreshInterval: typesv1.NewDuration(12 * time.Hour),
		DBDownloadTimeout: typesv1.NewDuration(time.Hour),
	}))
	r.Equal("/usr/local/bin/trivy", scanner.binary)
	r.Equal("/var/cache/trivy", scanner.cacheDir)
	r.Equal("/tmp/x", scanner.tempDir)
	r.Equal("registry.example.org/trivy-db:2", scanner.dbRepository)
	r.Equal("registry.example.org/trivy-java-db:1", scanner.javaDBRepository)
	r.Equal(3*time.Minute, scanner.timeout)
	r.Equal(12*time.Hour, scanner.refreshInterval)
	r.Equal(time.Hour, scanner.downloadTimeout)

	// What a configuration leaves open keeps its value: the defaults, or an option.
	defaults := New(WithCacheDir("/cache"), WithConfig(&trivyv1alpha1.Config{}), WithConfig(nil),
		WithBinary(""), WithTimeout(0), WithDBRefreshInterval(-1), WithDBDownloadTimeout(0))
	r.Equal("trivy", defaults.binary)
	r.Equal("/cache", defaults.cacheDir)
	r.Empty(defaults.dbRepository)
	r.Equal(10*time.Minute, defaults.timeout)
	r.Equal(6*time.Hour, defaults.refreshInterval)
	r.Equal(30*time.Minute, defaults.downloadTimeout)
}

func TestWithoutACacheDirTrivyUsesItsOwn(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	// The fake's stand-in for the cache directory trivy chooses by itself.
	t.Setenv(fakeDefaultCache, f.cacheDir)
	t.Setenv(fakeUpdatedAt, fakeBuilt.Format(time.RFC3339))
	scanner := New(WithBinary(os.Args[0]), WithTempDir(f.tempDir),
		WithDBRepository("registry.example.org/trivy-db:2"), WithDBDownloadTimeout(45*time.Minute))

	r.ErrorIs(scanner.LoadDB(t.Context()), ErrNotReady)
	r.NoError(scanner.RefreshDB(t.Context()))
	r.Equal([][]string{
		{"--version", "--format", "json"},
		{"image", "--download-db-only", "--quiet", "--skip-version-check", "--disable-telemetry", "--timeout", "45m0s", "--db-repository", "registry.example.org/trivy-db:2"},
		{"image", "--download-java-db-only", "--quiet", "--skip-version-check", "--disable-telemetry", "--timeout", "45m0s"},
		{"--version", "--format", "json"},
	}, f.runs())
	capabilities, err := scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(fakeBuilt, capabilities.DBUpdatedAt.UTC())

	f.reset()
	_, err = scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	r.NoError(err)
	r.NotContains(f.runs()[0], "--cache-dir")
}
