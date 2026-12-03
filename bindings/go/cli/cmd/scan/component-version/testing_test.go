package componentversion_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// The tests of the local trivy scanner run a fake trivy: the test binary itself,
// started with fakeTrivy set. It keeps its "databases" as metadata files in the cache
// directory it is given, as the real tool does, and reports one vulnerability for
// whatever it is asked to scan.
const (
	// fakeTrivy makes the test binary act as trivy.
	fakeTrivy = "OCM_SCAN_TEST_FAKE_TRIVY"
	// fakeTrivyJavaArchive, when set, says that what is scanned holds a Java archive.
	fakeTrivyJavaArchive = "OCM_SCAN_TEST_FAKE_TRIVY_JAVA_ARCHIVE"
	// fakeTrivyNoJavaDB is what trivy 0.76.2 writes when a scan needs the Java index
	// database and there is none.
	fakeTrivyNoJavaDB = "2026-01-01T00:00:00Z\tFATAL\tFatal error\trun error: rootfs scan error: scan error: scan failed: " +
		"failed analysis: post analysis error: post analysis error: Unable to initialize the Java DB: " +
		"Java DB update failed: '--skip-java-db-update' cannot be specified on the first run"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeTrivy) == "" {
		os.Exit(m.Run())
	}
	if err := runFakeTrivy(os.Args[1:]); err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

func runFakeTrivy(args []string) error {
	at := slices.Index(args, "--cache-dir")
	if at < 0 || at+1 >= len(args) {
		// The fake never touches a cache directory it was not given.
		return errors.New("the fake trivy needs --cache-dir")
	}
	cacheDir := args[at+1]
	metadata := func(dir string) string { return filepath.Join(cacheDir, dir, "metadata.json") }
	download := func(dir string) error {
		if err := os.MkdirAll(filepath.Join(cacheDir, dir), 0o750); err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339)
		return os.WriteFile(metadata(dir), []byte(`{"Version":2,"UpdatedAt":"`+now+`","DownloadedAt":"`+now+`"}`), 0o600)
	}

	switch {
	case args[0] == "--version":
		info := `{"Version":"0.76.2"`
		for member, dir := range map[string]string{"VulnerabilityDB": "db", "JavaDB": "java-db"} {
			if data, err := os.ReadFile(metadata(dir)); err == nil {
				info += `,"` + member + `":` + string(data)
			}
		}
		_, err := os.Stdout.WriteString(info + "}")
		return err
	case slices.Contains(args, "--download-db-only"):
		return download("db")
	case slices.Contains(args, "--download-java-db-only"):
		return download("java-db")
	}

	if _, err := os.Stat(metadata("db")); err != nil {
		return errors.New("FATAL\t'--skip-db-update' cannot be specified on the first run")
	}
	if os.Getenv(fakeTrivyJavaArchive) != "" {
		if _, err := os.Stat(metadata("java-db")); err != nil {
			return errors.New(fakeTrivyNoJavaDB)
		}
	}
	_, err := os.Stdout.WriteString(`{
  "bomFormat": "CycloneDX", "specVersion": "1.7", "version": 1,
  "components": [{"bom-ref": "pkg:apk/alpine/openssl@1.1.1", "type": "library", "name": "openssl", "version": "1.1.1", "purl": "pkg:apk/alpine/openssl@1.1.1"}],
  "vulnerabilities": [{
    "id": "CVE-2024-0001",
    "ratings": [{"source": {"name": "nvd"}, "score": 9.8, "severity": "critical", "method": "CVSSv31", "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}],
    "affects": [{"ref": "pkg:apk/alpine/openssl@1.1.1"}]
  }]
}`)
	return err
}

// stub is a scanner made of functions, served as a scanner service.
type stub struct {
	capabilities scan.Capabilities
	// report returns the report of a scan; nil reports the critical vulnerability.
	report func(req scan.Request) (*scan.Report, error)

	mu       sync.Mutex
	requests []scan.Request
	// contents holds, per request, what each part of its target held: the uploads are
	// gone when the scan is over.
	contents [][]string
}

func (s *stub) Capabilities(context.Context) (scan.Capabilities, error) {
	return s.capabilities, nil
}

func (s *stub) Scan(_ context.Context, req scan.Request) (*scan.Report, error) {
	contents := make([]string, len(req.Target.Parts))
	for i, part := range req.Target.Parts {
		var content bytes.Buffer
		if err := blob.Copy(&content, part.Content); err != nil {
			return nil, err
		}
		contents[i] = content.String()
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.contents = append(s.contents, contents)
	s.mu.Unlock()
	if s.report != nil {
		return s.report(req)
	}
	return newReport(req, scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability()}}), nil
}

// scannedResourceNames returns the names of the resources the stub was asked to scan, sorted.
func (s *stub) scannedResourceNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, len(s.requests))
	for i := range s.requests {
		names[i] = s.requests[i].Resource.ComponentName + "/" + s.requests[i].Resource.Name
	}
	slices.Sort(names)
	return names
}

// newVulnerabilityScannerStub returns a stub that calls itself name and reports
// vulnerabilities for anything.
func newVulnerabilityScannerStub(name string) *stub {
	return &stub{capabilities: scan.Capabilities{
		Name:         name,
		Version:      "1.2.3",
		DBUpdatedAt:  time.Date(2026, 11, 27, 7, 6, 44, 0, time.UTC),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	}}
}

func newReport(req scan.Request, results ...scan.PlatformResult) *scan.Report {
	now := time.Now().UTC()
	return &scan.Report{Target: req.Target.Kind, Results: results, StartedAt: now, FinishedAt: now}
}

// criticalVulnerability is the vulnerability the tests are about.
func criticalVulnerability() scan.VulnerabilityFinding {
	return scan.VulnerabilityFinding{
		PackageName:    "openssl",
		PackageVersion: "1.1.1",
		PURL:           "pkg:apk/alpine/openssl@1.1.1",
		CVE:            "CVE-2024-0001",
		CVSSScore:      new(9.8),
		CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		Severity:       "CRITICAL",
		RatingSource:   "nvd",
	}
}

// serveScanners serves the scanners as scanner services and returns the scan configuration
// that names them: an entry of the OCM configuration.
func serveScanners(t *testing.T, scanners map[string]scan.Scanner) map[string]any {
	t.Helper()
	entries := make([]any, 0, len(scanners))
	for _, name := range slices.Sorted(maps.Keys(scanners)) {
		server := httptest.NewServer(service.NewHandler(scanners[name], 4, t.TempDir()))
		t.Cleanup(server.Close)
		entries = append(entries, map[string]any{"name": name, "endpoint": server.URL})
	}
	return map[string]any{"type": "scan.config.ocm.software/v1alpha1", "scanners": entries}
}

// writeConfigFile writes an OCM configuration file with the given entries and returns its path.
func writeConfigFile(t *testing.T, entries ...map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"type":           "generic.config.ocm.software/v1",
		"configurations": entries,
	}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ocmconfig.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// writeFile writes a file with the given content and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// appConstructor describes example.org/app:1.0.0 with one resource of type blob.
const appConstructor = `
components:
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    resources:
      - name: data
        version: 1.0.0
        type: blob
        input:
          type: utf8/v1
          text: "some content"
`

// buildCTFRepository builds a CTF repository of the component versions a constructor describes
// and returns its path. files are written beside the constructor, name to content, for
// its file inputs to refer to.
func buildCTFRepository(t *testing.T, constructor string, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i+1 < len(files); i += 2 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, files[i]), []byte(files[i+1]), 0o600))
	}
	path := filepath.Join(dir, "constructor.yaml")
	require.NoError(t, os.WriteFile(path, []byte(constructor), 0o600))
	archive := filepath.Join(t.TempDir(), "transport-archive")
	_, err := test.OCM(t, test.WithArgs("add", "cv", "--constructor", path, "--repository", archive))
	require.NoError(t, err, "could not build the component version")
	return archive
}

// appReferenceInNewRepository returns the reference of example.org/app:1.0.0 in a fresh repository.
func appReferenceInNewRepository(t *testing.T) string {
	t.Helper()
	return buildCTFRepository(t, appConstructor) + "//example.org/app:1.0.0"
}

// writeOCILayoutTar returns an OCI image layout as tar: one image without layers. It is what
// the content of an image looks like to the command.
func writeOCILayoutTar(t *testing.T) string {
	t.Helper()
	const config = `{}`
	digest := func(content string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	}
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[]}`,
		digest(config), len(config))
	index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json",`+
		`"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:%s","size":%d}]}`,
		digest(manifest), len(manifest))

	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	for _, entry := range [][2]string{
		{"oci-layout", `{"imageLayoutVersion":"1.0.0"}`},
		{"index.json", index},
		{"blobs/sha256/" + digest(config), config},
		{"blobs/sha256/" + digest(manifest), manifest},
	} {
		require.NoError(t, writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: entry[0], Mode: 0o644, Size: int64(len(entry[1]))}))
		_, err := writer.Write([]byte(entry[1]))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return archive.String()
}

// runOCMScan runs "ocm scan component-version" and returns what it wrote to its output.
func runOCMScan(t *testing.T, args ...string) (string, error) {
	t.Helper()
	output, _, err := runOCMScanWithLogs(t, args...)
	return output, err
}

// runOCMScanWithLogs is runOCMScan that also returns the messages of what the command logged.
func runOCMScanWithLogs(t *testing.T, args ...string) (output string, logged []string, err error) {
	t.Helper()
	var out bytes.Buffer
	logs := test.NewJSONLogReader()
	_, err = test.OCM(t,
		test.WithArgs(append([]string{"scan", "component-version"}, args...)...),
		test.WithOutput(&out),
		test.WithErrorOutput(logs),
	)
	entries, listErr := logs.List()
	require.NoError(t, listErr)
	for _, entry := range entries {
		line := entry.Msg
		for _, key := range slices.Sorted(maps.Keys(entry.Extras)) {
			line += fmt.Sprintf(" %s=%v", key, entry.Extras[key])
		}
		logged = append(logged, line)
	}
	return out.String(), logged, err
}

// scanDocument is the JSON output of the command, as far as the tests read it.
type scanDocument struct {
	Scanner struct {
		Name        string     `json:"name"`
		Version     string     `json:"version"`
		DBUpdatedAt *time.Time `json:"db_updated_at"`
	} `json:"scanner"`
	TriagePolicy string `json:"triage_policy"`
	Results      []struct {
		Resource struct {
			ComponentName    string            `json:"component_name"`
			ComponentVersion string            `json:"component_version"`
			Name             string            `json:"name"`
			Version          string            `json:"version"`
			Type             string            `json:"type"`
			ExtraIdentity    map[string]string `json:"extra_identity"`
			Digest           string            `json:"digest"`
		} `json:"resource"`
		Target    string   `json:"target"`
		Platforms []string `json:"platforms"`
		Status    string   `json:"status"`
		Reason    string   `json:"reason"`
		Findings  []struct {
			Type                   string         `json:"type"`
			Platforms              []string       `json:"platforms"`
			Data                   map[string]any `json:"data"`
			Severity               string         `json:"severity"`
			SeverityValue          int            `json:"severity_value"`
			EffectiveSeverity      string         `json:"effective_severity"`
			EffectiveSeverityValue int            `json:"effective_severity_value"`
			DueDate                *string        `json:"due_date"`
			Rescoring              *struct {
				Severity      string `json:"severity"`
				Comment       string `json:"comment"`
				Scope         string `json:"scope"`
				Justification string `json:"justification"`
			} `json:"rescoring"`
			ExternalAssessment map[string]any `json:"external_assessment"`
		} `json:"findings"`
	} `json:"results"`
}

// runOCMScanJSON runs the command with JSON output and decodes it.
func runOCMScanJSON(t *testing.T, args ...string) (scanDocument, error) {
	t.Helper()
	output, err := runOCMScan(t, append(args, "-o", "json")...)
	return decodeScanDocument(t, output), err
}

// decodeScanDocument reads the JSON output of the command; no output is an empty document.
func decodeScanDocument(t *testing.T, output string) scanDocument {
	t.Helper()
	var document scanDocument
	if output != "" {
		require.NoError(t, json.Unmarshal([]byte(output), &document, json.RejectUnknownMembers(true)), "output: %s", output)
	}
	return document
}

// findTableRow returns the cells of the first row of a table that contains text.
func findTableRow(t *testing.T, table, text string) []string {
	t.Helper()
	for line := range strings.Lines(table) {
		if !strings.Contains(line, text) {
			continue
		}
		cells := strings.Split(line, "│")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		return cells
	}
	require.Failf(t, "no such row", "no row with %q in:\n%s", text, table)
	return nil
}
