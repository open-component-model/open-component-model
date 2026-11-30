package grype

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// The tests run a fake grype: the test binary itself, started with fakeMode set. It
// takes the arguments and the environment of the real tool, checks what the real tool
// checks (a database of an accepted age in the cache directory) and what the real tool
// silently gets wrong (an OCI layout that is not narrowed to one image), and writes
// CycloneDX in the shape of Grype's.
//
// Its "vulnerability database" says that a component is vulnerable when the hash of its
// name and version is even; an image has the components its manifest digest says. As
// the real tool, it finds more when it matches an inventory than when it scans the
// content the inventory was taken from: vulnerabilities with an id of 2025 are reported
// for an SBOM only.
const (
	// fakeMode makes the test binary act as grype.
	fakeMode = "GRYPE_TEST_FAKE"
	// fakeLog is the file the fake appends its runs to, one JSON object per line.
	fakeLog = "GRYPE_TEST_FAKE_LOG"
	// fakeFail makes a run fail whose arguments contain this text.
	fakeFail = "GRYPE_TEST_FAKE_FAIL"
	// fakeSleep makes a run whose arguments contain the text before the colon sleep for
	// the duration after it, for example "sbom:300ms".
	fakeSleep = "GRYPE_TEST_FAKE_SLEEP"
	// fakePublished is the build time of the database the fake can download (RFC 3339).
	// Default: an hour ago.
	fakePublished = "GRYPE_TEST_FAKE_PUBLISHED"
	// fakeOutput is written instead of the report of a scan.
	fakeOutput = "GRYPE_TEST_FAKE_OUTPUT"
	// fakeDefaultCache is the cache directory the fake uses without GRYPE_DB_CACHE_DIR.
	fakeDefaultCache = "GRYPE_TEST_FAKE_DEFAULT_CACHE"

	fakeVersion = "0.122.1"
	// fakeSchema is the directory of the database below the cache directory.
	fakeSchema = "6"
	// fakeDBFile is the database: a file that holds its build time.
	fakeDBFile = "vulnerability.db"
	// grypeSettings is the prefix of the environment variables grype reads.
	grypeSettings = "GRYPE_"
)

// errUpdateAvailable makes the fake exit as "grype db check" does when there is a newer
// database.
var errUpdateAvailable = errors.New("db upgrade available")

func TestMain(m *testing.M) {
	if os.Getenv(fakeMode) == "" {
		os.Exit(m.Run())
	}
	err := fakeGrype(os.Args[1:])
	if err == nil {
		os.Exit(0)
	}
	_, _ = os.Stderr.WriteString("[0000] ERROR " + err.Error() + "\n")
	if errors.Is(err, errUpdateAvailable) {
		os.Exit(exitUpdateAvailable)
	}
	os.Exit(1)
}

// fakeRun is one run of the fake: its arguments and the settings of grype in its
// environment.
type fakeRun struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

func fakeGrype(args []string) error {
	run := fakeRun{Args: args, Env: map[string]string{}}
	for _, variable := range os.Environ() {
		name, value, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, grypeSettings) && !strings.HasPrefix(name, fakeMode) && value != "" {
			run.Env[name] = value
		}
	}
	line := strings.Join(args, " ")
	if path := os.Getenv(fakeLog); path != "" {
		entry, err := json.Marshal(run, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if _, err := file.Write(append(entry, '\n')); err != nil {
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
		return errors.New("fake failure of: " + line)
	}

	// The real tool would update its database and look for a newer version of itself
	// on every run. The fake insists on what the driver has to switch off.
	if run.Env["GRYPE_DB_AUTO_UPDATE"] != "false" || run.Env["GRYPE_CHECK_FOR_APP_UPDATE"] != "false" {
		return errors.New("GRYPE_DB_AUTO_UPDATE and GRYPE_CHECK_FOR_APP_UPDATE must be false")
	}
	cacheDir := run.Env["GRYPE_DB_CACHE_DIR"]
	if cacheDir == "" {
		cacheDir = os.Getenv(fakeDefaultCache)
	}
	if cacheDir == "" {
		return errors.New("no cache directory")
	}
	maxAge := 120 * time.Hour
	if value := run.Env["GRYPE_DB_MAX_ALLOWED_BUILT_AGE"]; value != "" {
		var err error
		if maxAge, err = time.ParseDuration(value); err != nil {
			return err
		}
	}

	switch {
	case slices.Equal(args, []string{"version", "-o", "json"}):
		return fakeWrite(map[string]any{"application": "grype", "version": fakeVersion, "supportedDbSchema": 6})
	case slices.Equal(args, []string{"db", "status", "-o", "json"}):
		built, err := fakeInstalled(cacheDir, maxAge)
		status := map[string]any{"schemaVersion": "v6.1.10", "path": filepath.Join(cacheDir, fakeSchema, fakeDBFile), "valid": err == nil}
		if !built.IsZero() {
			status["built"] = built
		}
		if err != nil {
			status["error"] = err.Error()
		}
		return errors.Join(fakeWrite(status), err)
	case slices.Equal(args, []string{"db", "check"}):
		published, err := fakePublishedAt()
		if err != nil {
			return err
		}
		if built, _ := fakeInstalled(cacheDir, maxAge); built.Before(published) {
			return errUpdateAvailable
		}
		_, err = os.Stdout.WriteString("Installed DB version v6.1.10 was built on the same day\nNo update available\n")
		return err
	case slices.Equal(args, []string{"db", "update"}):
		published, err := fakePublishedAt()
		if err != nil {
			return err
		}
		if built, _ := fakeInstalled(cacheDir, maxAge); !built.Before(published) {
			_, err = os.Stdout.WriteString("No vulnerability database update available\n")
			return err
		}
		if _, err := time.ParseDuration(run.Env["GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT"]); err != nil {
			return fmt.Errorf("GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT: %w", err)
		}
		if err := writeFakeDB(cacheDir, published); err != nil {
			return err
		}
		_, err = os.Stdout.WriteString("Vulnerability database updated to latest version!\n")
		return err
	}

	// Anything else is a scan, and has exactly these arguments.
	if len(args) != 4 || !slices.Equal(args[1:], []string{"--by-cve", "-o", "cyclonedx-json"}) {
		return fmt.Errorf("unexpected arguments: %q", args)
	}
	if _, err := fakeInstalled(cacheDir, maxAge); err != nil {
		return err
	}
	if output := os.Getenv(fakeOutput); output != "" {
		_, err := os.Stdout.WriteString(output)
		return err
	}
	scheme, path, _ := strings.Cut(args[0], ":")
	var (
		inventory []fakeComponent
		err       error
	)
	switch scheme {
	case sourceSBOM:
		inventory, err = fakeSBOMInventory(path)
	case sourceOCILayout:
		inventory, err = fakeImageInventory(path)
	case sourceDirectory, sourceFile:
		inventory, err = fakeFilesInventory(scheme, path)
	default:
		err = fmt.Errorf("no source providers were able to resolve the input %q", args[0])
	}
	if err != nil {
		return err
	}
	return fakeWrite(fakeReport(inventory, scheme == sourceSBOM))
}

func fakeWrite(document any) error {
	encoded, err := json.Marshal(document, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(encoded)
	return err
}

func fakePublishedAt() (time.Time, error) {
	if value := os.Getenv(fakePublished); value != "" {
		return time.Parse(time.RFC3339, value)
	}
	return time.Now().UTC().Add(-time.Hour).Truncate(time.Second), nil
}

// fakeInstalled returns the build time of the database in cacheDir, and the error of
// the real tool for a database that is not there or too old.
func fakeInstalled(cacheDir string, maxAge time.Duration) (time.Time, error) {
	info, err := os.Stat(filepath.Join(cacheDir, fakeSchema, fakeDBFile))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, errors.New("database does not exist")
	}
	if err != nil {
		return time.Time{}, err
	}
	// A real database is some gigabytes: it is not read.
	if info.Size() > 64 {
		return time.Time{}, fmt.Errorf("%s is no database of the fake grype", cacheDir)
	}
	data, err := os.ReadFile(filepath.Join(cacheDir, fakeSchema, fakeDBFile))
	if err != nil {
		return time.Time{}, err
	}
	built, err := time.Parse(time.RFC3339, string(data))
	if err != nil {
		return time.Time{}, err
	}
	if age := time.Since(built); age > maxAge {
		return built, fmt.Errorf("the vulnerability database was built %s ago (max allowed age is %s)", age.Round(time.Hour), maxAge)
	}
	return built, nil
}

// writeFakeDB writes a database into cacheDir as the fake download does.
func writeFakeDB(cacheDir string, built time.Time) error {
	dir := filepath.Join(cacheDir, fakeSchema)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "import.json"), []byte(`{"source": "fake"}`), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, fakeDBFile), []byte(built.UTC().Format(time.RFC3339)), 0o600)
}

// fakeComponent is a component of a CycloneDX document.
type fakeComponent struct {
	Ref     string `json:"bom-ref"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	PURL    string `json:"purl,omitempty"`
}

// library returns a package as Grype writes it: its reference is its package URL with
// an id of Grype's own, its package URL is clean.
func library(name, version, purl string) fakeComponent {
	return fakeComponent{Ref: fmt.Sprintf("%s?package-id=%08x", purl, fakeHash(name, version)), Type: "library", Name: name, Version: version, PURL: purl}
}

func fakeHash(name, version string) uint32 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(name + "@" + version))
	return hash.Sum32()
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
		return nil, errors.New("failed to catalog: unable to decode sbom: sbom format not recognized")
	}
	inventory := make([]fakeComponent, 0, len(document.Components))
	for _, component := range document.Components {
		if component.Type == "library" {
			// What the document calls the package is not what Grype calls it.
			component = library(component.Name, component.Version, component.PURL)
		}
		inventory = append(inventory, component)
	}
	return inventory, nil
}

func fakeImageInventory(dir string) ([]fakeComponent, error) {
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, fmt.Errorf("no source providers were able to resolve the input: %w", err)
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
	// The real tool scans the image of the machine it runs on, without a word. The
	// fake insists on what the driver has to provide.
	if len(index.Manifests) != 1 || !strings.Contains(index.Manifests[0].MediaType, "manifest") {
		return nil, fmt.Errorf("index.json must hold exactly the one image manifest to scan, got %d entries", len(index.Manifests))
	}
	algorithm, hex, _ := strings.Cut(index.Manifests[0].Digest, ":")
	if _, err := os.Stat(filepath.Join(dir, "blobs", algorithm, hex)); err != nil {
		return nil, err
	}
	inventory := []fakeComponent{{Ref: "os:alpine@3.15.0", Type: "operating-system", Name: "alpine", Version: "3.15.0"}}
	for i := range 4 + int(hex[0])%4 {
		name := "pkg-" + hex[:8] + "-" + string(rune('a'+i))
		version := fmt.Sprintf("1.%d.0", i)
		inventory = append(inventory, library(name, version, "pkg:apk/alpine/"+name+"@"+version))
	}
	return inventory, nil
}

func fakeFilesInventory(scheme, path string) ([]fakeComponent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() != (scheme == sourceDirectory) {
		return nil, fmt.Errorf("no source providers were able to resolve the input %s:%s", scheme, path)
	}
	name := "example.org/" + scheme
	return []fakeComponent{library(name, "v1.0.0", "pkg:golang/"+name+"@v1.0.0")}, nil
}

// fakeReport returns the CycloneDX document of a scan. A document without components
// has neither components nor vulnerabilities, as the real tool's.
func fakeReport(inventory []fakeComponent, fromSBOM bool) map[string]any {
	report := map[string]any{
		"$schema":     "http://cyclonedx.org/schema/bom-1.7.schema.json",
		"bomFormat":   "CycloneDX",
		"specVersion": "1.7",
		"version":     1,
	}
	if len(inventory) == 0 {
		return report
	}

	// Every match is an entry of its own with one affected component. Its CVSS rating
	// names no source; the rating of source FIRST is the EPSS probability.
	epss := map[string]any{"source": map[string]any{"name": "FIRST"}, "score": 0.52, "method": "other"}
	match := func(id string, component fakeComponent, ratings ...any) map[string]any {
		source := map[string]any{"name": "alpine-distro-alpine-3.15"}
		return map[string]any{
			"id":         id,
			"source":     source,
			"references": []any{map[string]any{"id": id, "source": source}},
			"ratings":    append(ratings, epss),
			"affects":    []any{map[string]any{"ref": component.Ref}},
		}
	}
	scored := map[string]any{"score": 7.5, "severity": "high", "method": "CVSSv31", "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H"}

	vulnerabilities := []any{}
	libraries := 0
	for _, component := range inventory {
		if component.Type != "library" || component.Name == "" || component.Version == "" {
			continue
		}
		libraries++
		sum := fakeHash(component.Name, component.Version)
		if sum%2 == 0 {
			vulnerabilities = append(vulnerabilities, match(fmt.Sprintf("CVE-2026-%04d", sum%10000), component, scored))
		}
		// What only the match of an inventory finds: for the first package always.
		if fromSBOM && (libraries == 1 || sum%3 == 0) {
			vulnerabilities = append(vulnerabilities, match(fmt.Sprintf("CVE-2025-%04d", sum%10000), component, scored))
		}
		switch libraries {
		case 1:
			// Nobody has rated this one yet.
			vulnerabilities = append(vulnerabilities, match("CVE-2026-99999", component))
		case 2:
			// A severity without a score.
			vulnerabilities = append(vulnerabilities, match("CVE-2026-88888", component, map[string]any{"severity": "none", "method": "other"}))
		}
	}
	report["components"] = inventory
	report["vulnerabilities"] = vulnerabilities
	return report
}

// fake is the fake grype of one test.
type fake struct {
	t        *testing.T
	logPath  string
	cacheDir string
	tempDir  string
	// built is the build time of the database seed put in place.
	built time.Time
}

// useFake makes the scanners of the test run the fake grype. The test cannot run in
// parallel with others: the fake is chosen through the environment.
func useFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{
		t:        t,
		logPath:  filepath.Join(t.TempDir(), "grype.log"),
		cacheDir: filepath.Join(t.TempDir(), "cache"),
		tempDir:  t.TempDir(),
	}
	// Settings of grype in the environment of the test run would reach the fake as they
	// would reach the real tool.
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); strings.HasPrefix(name, grypeSettings) {
			t.Setenv(name, "")
		}
	}
	t.Setenv(fakeMode, "1")
	t.Setenv(fakeLog, f.logPath)
	return f
}

// options are the options of a scanner that runs the fake on the test's directories.
func (f *fake) options(more ...Option) []Option {
	return append([]Option{WithBinary(os.Args[0]), WithCacheDir(f.cacheDir), WithTempDir(f.tempDir)}, more...)
}

// seed puts a database into the cache directory, as an earlier download would have.
func (f *fake) seed(built time.Time) {
	f.t.Helper()
	require.NoError(f.t, writeFakeDB(f.cacheDir, built))
	f.built = built
}

// ready returns a scanner on a seeded database that is ready to scan.
func (f *fake) ready(more ...Option) *Scanner {
	f.t.Helper()
	f.seed(fakeBuilt())
	scanner := New(f.options(more...)...)
	require.NoError(f.t, scanner.LoadDB(f.t.Context()))
	f.reset()
	return scanner
}

// fakeBuilt is the build time of seeded databases: two hours ago, to the second.
func fakeBuilt() time.Time {
	return time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
}

// runs returns every run of the fake since the last reset.
func (f *fake) runs() []fakeRun {
	f.t.Helper()
	data, err := os.ReadFile(f.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(f.t, err)
	var runs []fakeRun
	for line := range strings.Lines(string(data)) {
		var run fakeRun
		require.NoError(f.t, json.Unmarshal([]byte(line), &run))
		runs = append(runs, run)
	}
	return runs
}

// commands returns the arguments of the runs whose arguments start with prefix.
func (f *fake) commands(prefix ...string) [][]string {
	f.t.Helper()
	var matching [][]string
	for _, run := range f.runs() {
		if len(run.Args) >= len(prefix) && slices.Equal(run.Args[:len(prefix)], prefix) {
			matching = append(matching, run.Args)
		}
	}
	return matching
}

// scans returns the arguments of the runs that scan, in order.
func (f *fake) scans() [][]string {
	f.t.Helper()
	var scans [][]string
	for _, run := range f.runs() {
		if strings.Contains(run.Args[0], ":") {
			scans = append(scans, run.Args)
		}
	}
	return scans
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
