package grype

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	grypev1alpha1 "ocm.software/open-component-model/bindings/go/scan/grype/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

var resource = scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage"}

// scanFlags are the arguments of every scan run after what is scanned.
var scanFlags = []string{"--by-cve", "-o", "cyclonedx-json"}

// layout returns a generated OCI layout as tar: an image index with one image per
// platform (linux/amd64, linux/arm64, ...) and one attestation manifest.
func layout(tb testing.TB, platforms int) (blob.ReadOnlyBlob, benchdata.Layout) {
	tb.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, platforms, 0)
	require.NoError(tb, err)
	return direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType)), description
}

// scanEnv is the environment every run of grype gets from a scanner with the default
// settings and the cache directory cacheDir.
func scanEnv(cacheDir string) map[string]string {
	return map[string]string{
		"GRYPE_DB_AUTO_UPDATE":             "false",
		"GRYPE_CHECK_FOR_APP_UPDATE":       "false",
		"GRYPE_DB_MAX_ALLOWED_BUILT_AGE":   "120h0m0s",
		"GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT": "30m0s",
		"GRYPE_DB_CACHE_DIR":               cacheDir,
	}
}

func keys(result scan.PlatformResult) []string {
	found := make([]string, 0, len(result.Vulnerabilities))
	for _, vulnerability := range result.Vulnerabilities {
		found = append(found, vulnerability.Key())
	}
	slices.Sort(found)
	return found
}

// onlyInInventory reports whether the fake reports the vulnerability for an inventory
// and not for the content the inventory was taken from.
func onlyInInventory(vulnerability scan.VulnerabilityFinding) bool {
	return strings.HasPrefix(vulnerability.CVE, "CVE-2025-")
}

func TestConformance(t *testing.T) {
	f := useFake(t)
	fixtures := scantest.NewFixtures(t)
	// The fake does not read programs: any content stands for one.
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

	without, err := f.ready().Capabilities(t.Context())
	require.NoError(t, err)
	require.False(t, without.FetchesByReference(), "a scanner without a fetcher does not say that it fetches")
}

func TestScanOCILayoutTakesTheInventoryOfEveryImageAndMatchesIt(t *testing.T) {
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

	// Two images, two runs of grype each: on the image, then on the inventory of the
	// image. None for the attestation manifest, and nothing else is run during a scan.
	runs := f.runs()
	r.Len(runs, 4)
	for i, run := range runs {
		r.Equal(scanEnv(f.cacheDir), run.Env)
		r.Len(run.Args, 4)
		r.Equal(scanFlags, run.Args[1:])
		scheme, path, _ := strings.Cut(run.Args[0], ":")
		r.True(filepath.IsAbs(path))
		if i%2 == 0 {
			r.Equal("oci-dir", scheme)
			r.Equal(runs[0].Args[0], run.Args[0], "the images share the unpacked layout")
		} else {
			r.Equal("sbom", scheme)
			r.Equal(".json", filepath.Ext(path))
		}
	}
	r.NotEqual(runs[1].Args[0], runs[3].Args[0], "every inventory is a file of its own")

	r.Equal(scan.TargetKindOCILayout, report.Target)
	r.Equal(f.built, report.DBUpdatedAt.UTC())
	r.False(report.StartedAt.Before(before))
	r.False(report.FinishedAt.Before(report.StartedAt))

	r.Len(report.Results, 2)
	rematch := scan.Target{Kind: scan.TargetKindSBOM}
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
		rematch.Parts = append(rematch.Parts, scan.Part{
			Platform:  result.Platform,
			MediaType: repository.MediaTypeCycloneDXJSON,
			Content:   direct.NewFromBytes(result.SBOM.Document),
		})

		// The findings are those of the inventory: among them what grype finds for an
		// inventory only.
		r.True(slices.ContainsFunc(result.Vulnerabilities, onlyInInventory), "the findings of the image run were reported")
		for _, vulnerability := range result.Vulnerabilities {
			r.Contains(vulnerability.PackageName, description.Images[i].Digest[7:15], "the findings of an image are its own")
			r.NotEmpty(vulnerability.PackageVersion)
			r.Regexp(`^CVE-202[56]-\d{4,5}$`, vulnerability.CVE)
			// The package URL is the one of the component, not Grype's reference to it.
			r.Equal("pkg:apk/alpine/"+vulnerability.PackageName+"@"+vulnerability.PackageVersion, vulnerability.PURL)
			// The rating has no source of its own: it is the one of the match.
			r.Equal("alpine-distro-alpine-3.15", vulnerability.RatingSource)
			if vulnerability.CVE == "CVE-2026-88888" {
				r.Nil(vulnerability.CVSSScore, "the EPSS probability is no score")
				r.Equal("NONE", vulnerability.Severity)
				continue
			}
			r.NotNil(vulnerability.CVSSScore)
			r.InDelta(7.5, *vulnerability.CVSSScore, 0)
			r.Equal("HIGH", vulnerability.Severity)
			r.Equal("AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", vulnerability.CVSSVector)
		}
	}
	// One vulnerability per image has no rating at all and is counted, not reported:
	// once per image, although grype ran twice on it. The components of the two
	// inventories are counted together.
	r.Equal(map[string]string{
		scan.DetailUnratedVulnerabilities: "2",
		clitool.DetailComponents:          strconv.Itoa(inventoried),
	}, report.Details)
	f.requireEmptyTemp()

	// Scanning the inventories later gives what the scan of the images gave.
	matched, err := scanner.Scan(t.Context(), scan.Request{Resource: resource, Target: rematch})
	r.NoError(err)
	r.Len(matched.Results, 2)
	for i := range report.Results {
		r.Equal(keys(report.Results[i]), keys(matched.Results[i]))
	}
	// The inventories are the caller's now: their components are not counted again.
	r.Equal(map[string]string{scan.DetailUnratedVulnerabilities: "2"}, matched.Details)
}

func TestScanSBOMRunsGrypeOncePerDocument(t *testing.T) {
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
		r.Equal(scanEnv(f.cacheDir), run.Env)
		r.Len(run.Args, 4)
		r.True(strings.HasPrefix(run.Args[0], "sbom:"+f.tempDir))
		r.Equal(".json", filepath.Ext(run.Args[0]))
		r.Equal(scanFlags, run.Args[1:])
		r.NotEqual(runs[(i+1)%2].Args[0], run.Args[0], "every document is a file of its own")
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

func TestScanArchiveAndFile(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	require.NoError(t, writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "bin/app", Mode: 0o755, Size: 3}))
	_, err := writer.Write([]byte("app"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	tests := []struct {
		kind    scan.TargetKind
		content blob.ReadOnlyBlob
		scheme  string
	}{
		{kind: scan.TargetKindArchive, content: direct.NewFromBytes(archive.Bytes(), direct.WithMediaType("application/x-tar")), scheme: "dir"},
		{kind: scan.TargetKindFile, content: direct.NewFromBytes([]byte("an executable")), scheme: "file"},
	}
	for _, tc := range tests {
		t.Run(string(tc.kind), func(t *testing.T) {
			r := require.New(t)
			f := useFake(t)
			// The fake fails unless its input is what the scheme says, so the run log
			// is enough.
			scanner := f.ready()

			report, err := scanner.Scan(t.Context(), scan.Request{
				Resource: resource,
				Target:   scan.Target{Kind: tc.kind, Parts: []scan.Part{{Content: tc.content}}},
			})
			r.NoError(err)

			scans := f.scans()
			r.Len(scans, 2)
			r.True(strings.HasPrefix(scans[0][0], tc.scheme+":"+f.tempDir))
			r.Equal(scanFlags, scans[0][1:])
			r.True(strings.HasPrefix(scans[1][0], "sbom:"+f.tempDir))
			r.Equal(scanFlags, scans[1][1:])

			r.Len(report.Results, 1)
			r.Empty(report.Results[0].Platform)
			r.Empty(report.Results[0].Digest)
			r.NotNil(report.Results[0].SBOM)
			r.Contains(string(report.Results[0].SBOM.Document), "example.org/"+tc.scheme)
			r.True(slices.ContainsFunc(report.Results[0].Vulnerabilities, onlyInInventory))
			f.requireEmptyTemp()
		})
	}
}

func TestAFailingRunFailsTheScan(t *testing.T) {
	tests := []struct {
		name    string
		fail    string
		wantErr string
		runs    int
	}{
		{name: "on the first image", fail: "oci-dir:", wantErr: "grype oci-dir (linux/amd64)", runs: 1},
		{name: "on the inventory of the first image", fail: "sbom:", wantErr: "grype sbom (linux/amd64)", runs: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			f := useFake(t)
			scanner := f.ready()
			content, _ := layout(t, 3)
			t.Setenv(fakeFail, tc.fail)

			report, err := scanner.Scan(t.Context(), scan.Request{
				Resource: resource,
				Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
			})
			r.Nil(report, "there are no partial reports")
			var toolError *scan.ToolError
			r.ErrorAs(err, &toolError)
			// Grype is not told to be quiet, so that it says why it failed.
			r.Contains(toolError.Stderr, "[0000] ERROR fake failure of: "+tc.fail)
			r.ErrorContains(err, tc.wantErr)
			r.Len(f.runs(), tc.runs, "the scan ends with the first failure")
			f.requireEmptyTemp()
		})
	}
}

func TestOutputThatIsNoCycloneDXFailsTheScan(t *testing.T) {
	t.Run("of an sbom", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakeOutput, "[0000]  WARN something on the wrong stream")

		report, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
		})
		r.Nil(report)
		r.ErrorContains(err, "grype sbom: output for sbom linux/amd64")
		r.Len(f.runs(), 1)
		f.requireEmptyTemp()
	})

	t.Run("of content", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakeOutput, "[0000]  WARN something on the wrong stream")

		report, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("x"))}}},
		})
		r.Nil(report)
		r.ErrorContains(err, "grype file: output for file")
		r.Len(f.runs(), 1, "what is no inventory is not matched")
		f.requireEmptyTemp()
	})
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
			Name:          "grype",
			Version:       fakeVersion,
			DBUpdatedAt:   f.built,
			FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability},
			ResourceTypes: []string{"blob", "directoryTree", "executable", "ociArtifact", "ociImage", "sbom"},
			TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
		}, capabilities)
	}
	// The scanner service asks before every scan: the answer must not cost a process.
	r.Empty(f.runs(), "Capabilities runs no command")
}

func TestNotReadyWithoutAUsableDatabase(t *testing.T) {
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

	t.Run("before the database was looked at", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt())
		requireNotReady(t, New(f.options()...), "has not been loaded yet")
		require.Empty(t, f.runs())
	})

	t.Run("without a database", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		err := scanner.LoadDB(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		// The reason is the one grype gives.
		requireNotReady(t, scanner, "no usable vulnerability database in "+f.cacheDir)
		requireNotReady(t, scanner, "[0000] ERROR database does not exist")
		runs := f.runs()
		require.Len(t, runs, 2)
		require.Equal(t, []string{"version", "-o", "json"}, runs[0].Args)
		require.Equal(t, []string{"db", "status", "-o", "json"}, runs[1].Args)
		require.Equal(t, scanEnv(f.cacheDir), runs[1].Env)
	})

	t.Run("with a database grype finds too old", func(t *testing.T) {
		f := useFake(t)
		f.seed(time.Now().Add(-121 * time.Hour))
		scanner := New(f.options()...)
		require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNotReady)
		requireNotReady(t, scanner, "max allowed age is 120h0m0s")
	})

	t.Run("the maximum age is the one grype is told", func(t *testing.T) {
		f := useFake(t)
		f.seed(time.Now().Add(-121 * time.Hour))
		scanner := New(f.options(WithDBMaxAge(240 * time.Hour))...)
		require.NoError(t, scanner.LoadDB(t.Context()))
		require.Equal(t, "240h0m0s", f.runs()[1].Env["GRYPE_DB_MAX_ALLOWED_BUILT_AGE"])
		_, err := scanner.Scan(t.Context(), sbom)
		require.NoError(t, err)
	})

	t.Run("once the database has become too old, without a look at it", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		_, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)

		// Time passes: the database that was loaded is now older than the maximum age.
		loaded := *scanner.database.Load()
		loaded.built = time.Now().Add(-120*time.Hour - time.Minute)
		scanner.database.Store(&loaded)
		requireNotReady(t, scanner, "was built 120h1m0s ago, the maximum age is 120h0m0s")
		require.Empty(t, f.runs(), "no command is run to find out")
	})

	t.Run("ready once a database is there", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNotReady)
		f.seed(fakeBuilt())
		require.NoError(t, scanner.LoadDB(t.Context()))
		_, err := scanner.Scan(t.Context(), sbom)
		require.NoError(t, err)
	})
}

func TestEveryRunOfGrypeIsASpan(t *testing.T) {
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

	t.Setenv(fakeFail, "sbom:")
	_, err = scanner.Scan(ctx, scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	r.Error(err)
	parent.End()

	spans := exporter.GetSpans()
	r.Len(spans, 6)
	for i, want := range []struct {
		source, platform string
		failed           bool
	}{
		{source: "oci-dir", platform: description.Images[0].Platform},
		{source: "sbom", platform: description.Images[0].Platform},
		{source: "oci-dir", platform: description.Images[1].Platform},
		{source: "sbom", platform: description.Images[1].Platform},
		{source: "sbom", platform: "linux/amd64", failed: true},
	} {
		span := spans[i]
		r.Equal("grype.scan", span.Name)
		r.Equal(scan.TracerName, span.InstrumentationScope.Name)
		r.Equal(parent.SpanContext().SpanID(), span.Parent.SpanID())
		r.ElementsMatch([]attribute.KeyValue{
			attribute.String("grype.source", want.source),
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
	tempDir := t.TempDir()
	scanner := New(WithTempDir(tempDir), WithConfig(&grypev1alpha1.Config{
		Binary:            "/usr/local/bin/grype",
		CacheDir:          "/var/cache/grype",
		DBUpdateURL:       "https://mirror.example.org/databases",
		ScanTimeout:       typesv1.NewDuration(3 * time.Minute),
		DBRefreshInterval: typesv1.NewDuration(12 * time.Hour),
		DBDownloadTimeout: typesv1.NewDuration(time.Hour),
		DBMaxAge:          typesv1.NewDuration(48 * time.Hour),
	}))
	r.Equal("/usr/local/bin/grype", scanner.binary)
	r.Equal("/var/cache/grype", scanner.cacheDir)
	r.Equal(tempDir, scanner.tempDir)
	r.Equal("https://mirror.example.org/databases", scanner.updateURL)
	r.Equal(3*time.Minute, scanner.timeout)
	r.Equal(12*time.Hour, scanner.refreshInterval)
	r.Equal(time.Hour, scanner.downloadTimeout)
	r.Equal(48*time.Hour, scanner.maxAge)
	r.ElementsMatch([]string{
		"GRYPE_DB_AUTO_UPDATE=false",
		"GRYPE_CHECK_FOR_APP_UPDATE=false",
		"GRYPE_DB_MAX_ALLOWED_BUILT_AGE=48h0m0s",
		"GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT=1h0m0s",
		"GRYPE_DB_CACHE_DIR=/var/cache/grype",
		"GRYPE_DB_UPDATE_URL=https://mirror.example.org/databases",
	}, scanner.env(scanner.cacheDir))

	// What a configuration leaves open keeps its value: the defaults, or an option.
	defaults := New(WithCacheDir("/cache"), WithConfig(&grypev1alpha1.Config{}), WithConfig(nil),
		WithBinary(""), WithTimeout(0), WithDBRefreshInterval(-1), WithDBDownloadTimeout(0), WithDBMaxAge(0))
	r.Equal("grype", defaults.binary)
	r.Equal("/cache", defaults.cacheDir)
	r.Empty(defaults.updateURL)
	r.Equal(10*time.Minute, defaults.timeout)
	r.Equal(6*time.Hour, defaults.refreshInterval)
	r.Equal(30*time.Minute, defaults.downloadTimeout)
	r.Equal(120*time.Hour, defaults.maxAge)
}

func TestWithoutACacheDirGrypeUsesItsOwn(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	// The fake's stand-in for the cache directory grype chooses by itself.
	t.Setenv(fakeDefaultCache, f.cacheDir)
	published := fakeBuilt()
	t.Setenv(fakePublished, published.Format(time.RFC3339))
	scanner := New(WithBinary(os.Args[0]), WithTempDir(f.tempDir), WithDBDownloadTimeout(45*time.Minute))

	r.ErrorIs(scanner.LoadDB(t.Context()), ErrNotReady)
	f.reset()
	// Grype updates its own cache in place: nothing is staged, nothing is swapped.
	r.NoError(scanner.RefreshDB(t.Context()))
	runs := f.runs()
	r.Len(runs, 3)
	r.Equal([]string{"db", "update"}, runs[0].Args)
	r.Equal([]string{"version", "-o", "json"}, runs[1].Args)
	r.Equal([]string{"db", "status", "-o", "json"}, runs[2].Args)
	for _, run := range runs {
		r.Equal(map[string]string{
			"GRYPE_DB_AUTO_UPDATE":             "false",
			"GRYPE_CHECK_FOR_APP_UPDATE":       "false",
			"GRYPE_DB_MAX_ALLOWED_BUILT_AGE":   "120h0m0s",
			"GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT": "45m0s",
		}, run.Env)
	}
	capabilities, err := scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(published, capabilities.DBUpdatedAt.UTC())

	f.reset()
	_, err = scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	r.NoError(err)
	r.NotContains(f.runs()[0].Env, "GRYPE_DB_CACHE_DIR")
}

// Given a relative directory the real grype can read files outside of it. The units of
// a target have absolute paths; the inventory the scanner writes itself has one too,
// whatever the temporary directory it was given.
func TestATemporaryDirectoryIsResolvedOnce(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	base := t.TempDir()
	t.Chdir(base)
	r.NoError(os.Mkdir("work", 0o750))
	scanner := f.ready(WithTempDir("work"))
	r.True(filepath.IsAbs(scanner.tempDir), scanner.tempDir)
	r.Equal("work", filepath.Base(scanner.tempDir))

	// The working directory changes; the scanner keeps the directory it resolved.
	t.Chdir(t.TempDir())
	_, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("an executable"))}}},
	})
	r.NoError(err)

	scans := f.scans()
	r.Len(scans, 2)
	for i, scheme := range []string{"file", "sbom"} {
		got, path, _ := strings.Cut(scans[i][0], ":")
		r.Equal(scheme, got)
		r.True(filepath.IsAbs(path), scans[i][0])
		r.True(strings.HasPrefix(path, scanner.tempDir+string(filepath.Separator)), scans[i][0])
	}
	entries, err := os.ReadDir(filepath.Join(base, "work"))
	r.NoError(err)
	r.Empty(entries, "a scan removes what it laid out")

	// Without a directory it is the system's, resolved as well.
	r.True(filepath.IsAbs(New().tempDir))
}
