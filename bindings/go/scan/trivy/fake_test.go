package trivy

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// The tests run a fake trivy: the test binary itself, started with fakeMode set. It
// takes the arguments of the real tool, checks what the real tool checks (a database in
// the cache directory, an OCI layout narrowed to one image) and writes CycloneDX in the
// shape of Trivy's. Its "vulnerability database" says that a component is vulnerable
// when the hash of its name and version is even; an image has the components its
// manifest digest says. Scanning the inventory of an image therefore finds what
// scanning the image found, as with the real tool.
const (
	// fakeMode makes the test binary act as trivy.
	fakeMode = "TRIVY_TEST_FAKE"
	// fakeLog is the file the fake appends its arguments to, one run per line,
	// separated by tabs.
	fakeLog = "TRIVY_TEST_FAKE_LOG"
	// fakeFail makes a run fail whose arguments contain this text.
	fakeFail = "TRIVY_TEST_FAKE_FAIL"
	// fakeSleep makes a run whose arguments contain the text before the colon sleep for
	// the duration after it, for example "image:300ms".
	fakeSleep = "TRIVY_TEST_FAKE_SLEEP"
	// fakeUpdatedAt is the build time of the databases the fake downloads (RFC 3339).
	fakeUpdatedAt = "TRIVY_TEST_FAKE_UPDATED_AT"
	// fakeOutput is written instead of the report of a scan.
	fakeOutput = "TRIVY_TEST_FAKE_OUTPUT"
	// fakeDefaultCache is the cache directory the fake uses without --cache-dir.
	fakeDefaultCache = "TRIVY_TEST_FAKE_DEFAULT_CACHE"
	// fakeJavaArchive, when set, says that what is scanned holds a Java archive: the
	// scan needs the Java index database, as with the real tool.
	fakeJavaArchive = "TRIVY_TEST_FAKE_JAVA_ARCHIVE"
	// fakeNoJavaDB is what trivy 0.76.2 writes when a scan needs the Java index database
	// and there is none (after its timestamp and "FATAL").
	fakeNoJavaDB = "Fatal error\trun error: rootfs scan error: scan error: scan failed: failed analysis: " +
		"post analysis error: post analysis error: Unable to initialize the Java DB: Java DB update failed: " +
		"'--skip-java-db-update' cannot be specified on the first run"

	fakeVersion = "0.76.2"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeMode) == "" {
		os.Exit(m.Run())
	}
	if err := fakeTrivy(os.Args[1:]); err != nil {
		_, _ = os.Stderr.WriteString("2026-01-01T00:00:00Z\tFATAL\t" + err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

func fakeTrivy(args []string) error {
	line := strings.Join(args, "\t")
	if path := os.Getenv(fakeLog); path != "" {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if _, err := file.WriteString(line + "\n"); err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	if text, pause, ok := strings.Cut(os.Getenv(fakeSleep), ":"); ok && strings.Contains(line, text) {
		duration, err := time.ParseDuration(pause)
		if err != nil {
			return err
		}
		time.Sleep(duration)
	}
	if text := os.Getenv(fakeFail); text != "" && strings.Contains(line, text) {
		return errors.New("fake failure of: " + strings.Join(args, " "))
	}

	cacheDir := os.Getenv(fakeDefaultCache)
	if i := slices.Index(args, "--cache-dir"); i >= 0 && i+1 < len(args) {
		cacheDir = args[i+1]
	}
	if cacheDir == "" {
		return errors.New("no cache directory")
	}

	switch {
	case args[0] == "--version":
		return fakeVersionInfo(cacheDir)
	case slices.Contains(args, "--download-db-only"):
		return fakeDownload(cacheDir, "db", "trivy.db")
	case slices.Contains(args, "--download-java-db-only"):
		return fakeDownload(cacheDir, "java-db", "trivy-java.db")
	}

	if _, err := os.Stat(filepath.Join(cacheDir, "db", "metadata.json")); err != nil {
		return errors.New("--skip-db-update cannot be specified on the first run")
	}
	if os.Getenv(fakeJavaArchive) != "" {
		if _, err := os.Stat(filepath.Join(cacheDir, "java-db", "metadata.json")); err != nil {
			return errors.New(fakeNoJavaDB)
		}
	}
	if output := os.Getenv(fakeOutput); output != "" {
		_, err := os.Stdout.WriteString(output)
		return err
	}
	var inventory []fakeComponent
	var err error
	switch args[0] {
	case "sbom":
		inventory, err = fakeSBOMInventory(args[len(args)-1])
	case "image":
		if args[len(args)-2] != "--input" {
			return errors.New("image without --input")
		}
		if inventory, err = fakeImageInventory(args[len(args)-1]); err == nil {
			err = fakeAnalyseLayers(args[len(args)-1], cacheDir, slices.Contains(args, "memory"))
		}
	case "rootfs":
		inventory, err = fakeRootfsInventory(args[len(args)-1])
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		return err
	}
	document, err := json.Marshal(fakeReport(inventory), ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(document)
	return err
}

// fakeMetadata is the metadata.json of a database.
type fakeMetadata struct {
	Version      int       `json:"Version"`
	NextUpdate   time.Time `json:"NextUpdate"`
	UpdatedAt    time.Time `json:"UpdatedAt"`
	DownloadedAt time.Time `json:"DownloadedAt"`
}

func fakeVersionInfo(cacheDir string) error {
	info := map[string]any{"Version": fakeVersion}
	for member, dir := range map[string]string{"VulnerabilityDB": "db", "JavaDB": "java-db"} {
		data, err := os.ReadFile(filepath.Join(cacheDir, dir, "metadata.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var metadata fakeMetadata
		if err := json.Unmarshal(data, &metadata); err != nil {
			return err
		}
		info[member] = metadata
	}
	document, err := json.Marshal(info, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(document)
	return err
}

func fakeDownload(cacheDir, dir, file string) error {
	updatedAt := time.Now().UTC().Add(-time.Hour)
	if value := os.Getenv(fakeUpdatedAt); value != "" {
		var err error
		if updatedAt, err = time.Parse(time.RFC3339, value); err != nil {
			return err
		}
	}
	return writeFakeDB(cacheDir, dir, file, updatedAt, time.Now().UTC())
}

// writeFakeDB writes a database as the fake download does. The database file holds its
// build time, so that a test can tell which one is in place.
func writeFakeDB(cacheDir, dir, file string, updatedAt, downloadedAt time.Time) error {
	if err := os.MkdirAll(filepath.Join(cacheDir, dir), 0o750); err != nil {
		return err
	}
	metadata, err := json.Marshal(fakeMetadata{
		Version:      2,
		NextUpdate:   updatedAt.Add(24 * time.Hour),
		UpdatedAt:    updatedAt,
		DownloadedAt: downloadedAt,
	}, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(cacheDir, dir, "metadata.json"), metadata, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cacheDir, dir, file), []byte(updatedAt.Format(time.RFC3339)), 0o600)
}

// fakeComponent is a component of a CycloneDX document.
type fakeComponent struct {
	Ref     string `json:"bom-ref"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	PURL    string `json:"purl,omitempty"`
}

func fakeSBOMInventory(path string) ([]fakeComponent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var document struct {
		Format     string          `json:"bomFormat"`
		Components []fakeComponent `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil || document.Format != "CycloneDX" {
		return nil, errors.New("SBOM decode error: unknown scanning is not yet supported")
	}
	return document.Components, nil
}

func fakeImageInventory(dir string) ([]fakeComponent, error) {
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, fmt.Errorf("stat %s: not an oci layout directory: %w", dir, err)
	}
	var index struct {
		Manifests []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, err
	}
	// The real tool scans the first manifest of whatever it is given, without a word.
	// The fake insists on what the driver has to provide.
	if len(index.Manifests) != 1 || !strings.Contains(index.Manifests[0].MediaType, "manifest") {
		return nil, fmt.Errorf("index.json must hold exactly the one image manifest to scan, got %d entries", len(index.Manifests))
	}
	algorithm, hex, _ := strings.Cut(index.Manifests[0].Digest, ":")
	if _, err := os.Stat(filepath.Join(dir, "blobs", algorithm, hex)); err != nil {
		return nil, err
	}
	components := make([]fakeComponent, 4+int(hex[0])%4)
	for i := range components {
		name := "pkg-" + hex[:8] + "-" + string(rune('a'+i))
		version := fmt.Sprintf("1.%d.0", i)
		purl := "pkg:apk/alpine/" + name + "@" + version
		components[i] = fakeComponent{Ref: purl, Type: "library", Name: name, Version: version, PURL: purl}
	}
	return components, nil
}

// fakeAnalyseLayers does with the layers of the image of a layout what the real tool
// does: a layer its cache on disk knows is not read, every other layer is read, which
// fails when it is not in the layout, and is known from then on. A run with the cache
// in memory knows nothing and keeps nothing.
func fakeAnalyseLayers(dir, cacheDir string, memory bool) error {
	read := func(digest string, document any) error {
		algorithm, hex, _ := strings.Cut(digest, ":")
		data, err := os.ReadFile(filepath.Join(dir, "blobs", algorithm, hex))
		if err != nil {
			return err
		}
		return json.Unmarshal(data, document)
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return err
	}
	var manifest struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := read(index.Manifests[0].Digest, &manifest); err != nil {
		return err
	}
	var config struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := read(manifest.Config.Digest, &config); err != nil {
		return err
	}
	analysed := filepath.Join(cacheDir, "fanal")
	for i, layer := range manifest.Layers {
		diffID := layer.Digest
		if i < len(config.RootFS.DiffIDs) {
			diffID = config.RootFS.DiffIDs[i]
		}
		known := filepath.Join(analysed, strings.ReplaceAll(diffID, ":", "-"))
		if _, err := os.Stat(known); err == nil && !memory {
			continue
		}
		algorithm, hex, _ := strings.Cut(layer.Digest, ":")
		file := filepath.Join(dir, "blobs", algorithm, hex)
		if _, err := os.Lstat(file); err != nil {
			return fmt.Errorf("failed to analyze layer (%s): unable to get uncompressed layer %s: failed to get the layer content (%s): lstat %s: no such file or directory",
				diffID, diffID, diffID, file)
		}
		if memory {
			continue
		}
		if err := os.MkdirAll(analysed, 0o700); err != nil {
			return err
		}
		// What the real tool keeps about a layer has a size.
		if err := os.WriteFile(known, []byte(strings.Repeat("analysis ", 100)), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// fakeRootfsInventory is the inventory of a directory or of a file. As the real tool,
// the fake takes a file for a program only when it has an executable bit: a file
// without one is scanned without complaint and has nothing in it.
func fakeRootfsInventory(path string) ([]fakeComponent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	kind := "file"
	if info.IsDir() {
		kind = "dir"
	} else if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return nil, nil
	}
	purl := "pkg:golang/example.org/" + kind + "@v1.0.0"
	return []fakeComponent{{Ref: purl, Type: "library", Name: "example.org/" + kind, Version: "v1.0.0", PURL: purl}}, nil
}

// fakeVulnerable is the fake vulnerability database.
func fakeVulnerable(c fakeComponent) (id string, vulnerable bool) {
	if c.Name == "" || c.Version == "" {
		return "", false
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(c.Name + "@" + c.Version))
	sum := hash.Sum32()
	return fmt.Sprintf("CVE-2026-%04d", sum%10000), sum%2 == 0
}

// fakeReport returns the CycloneDX document of a scan: the inventory, a vulnerability
// for every vulnerable component, and one vulnerability nobody has rated yet.
func fakeReport(inventory []fakeComponent) map[string]any {
	vulnerabilities := []any{}
	for _, component := range inventory {
		id, vulnerable := fakeVulnerable(component)
		if !vulnerable {
			continue
		}
		vulnerabilities = append(vulnerabilities, map[string]any{
			"id":     id,
			"source": map[string]any{"name": "alpine"},
			"ratings": []any{
				map[string]any{"source": map[string]any{"name": "alma"}, "severity": "low"},
				map[string]any{
					"source": map[string]any{"name": "nvd"}, "score": 7.5, "severity": "high", "method": "CVSSv31",
					"vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H",
				},
			},
			"description": "A fake vulnerability of " + component.Name,
			"affects":     []any{map[string]any{"ref": component.Ref}},
		})
	}
	if len(inventory) > 0 {
		vulnerabilities = append(vulnerabilities, map[string]any{
			"id":      "CVE-2026-99999",
			"ratings": []any{},
			"affects": []any{map[string]any{"ref": inventory[0].Ref}},
		})
	}
	if inventory == nil {
		inventory = []fakeComponent{}
	}
	return map[string]any{
		"$schema":         "http://cyclonedx.org/schema/bom-1.7.schema.json",
		"bomFormat":       "CycloneDX",
		"specVersion":     "1.7",
		"version":         1,
		"components":      inventory,
		"vulnerabilities": vulnerabilities,
	}
}

// fake is the fake trivy of one test.
type fake struct {
	t        *testing.T
	logPath  string
	cacheDir string
	tempDir  string
}

// useFake makes the scanners of the test run the fake trivy. The test cannot run in
// parallel with others: the fake is chosen through the environment.
func useFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{
		t:        t,
		logPath:  filepath.Join(t.TempDir(), "trivy.log"),
		cacheDir: filepath.Join(t.TempDir(), "cache"),
		tempDir:  t.TempDir(),
	}
	t.Setenv(fakeMode, "1")
	t.Setenv(fakeLog, f.logPath)
	return f
}

// options are the options of a scanner that runs the fake on the test's directories.
func (f *fake) options(more ...Option) []Option {
	return append([]Option{WithBinary(os.Args[0]), WithCacheDir(f.cacheDir), WithTempDir(f.tempDir)}, more...)
}

// seed puts both databases into the cache directory, as an earlier download would have.
func (f *fake) seed(updatedAt, downloadedAt time.Time) {
	f.t.Helper()
	require.NoError(f.t, writeFakeDB(f.cacheDir, "db", "trivy.db", updatedAt, downloadedAt))
	require.NoError(f.t, writeFakeDB(f.cacheDir, "java-db", "trivy-java.db", updatedAt, downloadedAt))
}

// ready returns a scanner on seeded databases that is ready to scan.
func (f *fake) ready(more ...Option) *Scanner {
	f.t.Helper()
	f.seed(fakeBuilt, time.Now().UTC())
	scanner := New(f.options(more...)...)
	require.NoError(f.t, scanner.LoadDB(f.t.Context()))
	f.reset()
	return scanner
}

// fakeBuilt is the build time of seeded databases: two days ago, to the second. It is
// within the maximum age of a scanner, and so is a database built a day after it.
var fakeBuilt = time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)

// runs returns the arguments of every run of the fake since the last reset.
func (f *fake) runs() [][]string {
	f.t.Helper()
	data, err := os.ReadFile(f.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(f.t, err)
	var runs [][]string
	for line := range strings.Lines(string(data)) {
		runs = append(runs, strings.Split(strings.TrimSuffix(line, "\n"), "\t"))
	}
	return runs
}

// commands returns the runs of the fake whose first argument is command.
func (f *fake) commands(command string) [][]string {
	f.t.Helper()
	var matching [][]string
	for _, run := range f.runs() {
		if run[0] == command {
			matching = append(matching, run)
		}
	}
	return matching
}

func (f *fake) reset() {
	f.t.Helper()
	err := os.Remove(f.logPath)
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(f.t, err)
	}
}

// requireEmptyTemp checks that a scan left nothing behind.
func (f *fake) requireEmptyTemp() {
	f.t.Helper()
	entries, err := os.ReadDir(f.tempDir)
	require.NoError(f.t, err)
	require.Empty(f.t, entries, "a scan removes what it laid out")
}
