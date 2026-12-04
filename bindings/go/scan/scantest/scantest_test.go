package scantest

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// fakeScanner is a complete scanner without a tool: its "vulnerability database" says
// that a component is vulnerable when the hash of its name and version is divisible by
// three. Like a real driver it lays targets out with clitool, takes an inventory of
// content and matches inventories. Each fault makes it break the contract in one way.
type fakeScanner struct {
	tempDir string

	noName            bool // capabilities without a name
	acceptsEverything bool // scans kinds it does not declare
	reversed          bool // results of an sbom target in reverse order
	attestations      bool // a result too many for a layout
	noVersion         bool // vulnerabilities without package version
	undeclared        bool // a finding of a type that is not declared
	arrayData         bool // a finding whose data is not an object
	forgetful         bool // matching an sbom finds less than the content scan
	sbomForSBOM       bool // an sbom in the result of an sbom target
	oneSBOM           bool // an sbom for only one of the images
	blind             bool // the inventory of a file has nothing in it

	// unattributed is no fault: the scanner cannot tell platforms apart and gives one
	// result without a platform for an sbom target, as the contract allows.
	unattributed bool
	// The faults of such a scanner.
	namedSingle bool // its one result names a platform
	extraResult bool // a result too many for an sbom target
}

const fakeFindingType scan.FindingType = "finding/fake"

// fakeDBUpdatedAt has a zone and a monotonic reading, as a time a driver measured has.
var fakeDBUpdatedAt = time.Now().Add(-time.Hour)

func (s *fakeScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	declared := scan.Capabilities{
		Name:          "fake",
		Version:       "1.0.0",
		DBUpdatedAt:   fakeDBUpdatedAt,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability, fakeFindingType},
		ResourceTypes: []string{"ociImage", "sbom"},
		TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindFile},
	}
	if s.noName {
		declared.Name = ""
	}
	return declared, nil
}

func (s *fakeScanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	declared, _ := s.Capabilities(ctx)
	if !declared.AcceptsTarget(req.Target.Kind) && !s.acceptsEverything {
		return nil, fmt.Errorf("%w: target kind %q", scan.ErrUnsupported, req.Target.Kind)
	}
	started := time.Now()
	units, cleanup, err := clitool.Units(ctx, req.Target, s.tempDir)
	defer cleanup()
	if err != nil {
		if s.acceptsEverything {
			return &scan.Report{Target: req.Target.Kind, Results: []scan.PlatformResult{{}}, StartedAt: started, FinishedAt: time.Now()}, nil
		}
		return nil, err
	}

	report := &scan.Report{Target: req.Target.Kind, DBUpdatedAt: declared.DBUpdatedAt, StartedAt: started}
	for i, unit := range units {
		if err := unit.Activate(); err != nil {
			return nil, err
		}
		result := scan.PlatformResult{Platform: unit.Platform, Digest: unit.Digest}
		var inventory []byte
		if unit.Kind == scan.TargetKindSBOM {
			if inventory, err = readFile(unit.Path); err != nil {
				return nil, err
			}
		} else {
			// The inventory of an image: generated, different for every platform.
			if inventory, err = cyclonedx.StripVulnerabilities(benchdata.CycloneDX(30+10*i, 0)); err != nil {
				return nil, err
			}
			if s.blind && unit.Kind == scan.TargetKindFile {
				inventory = []byte(`{"bomFormat":"CycloneDX","specVersion":"1.7","version":1,"components":[]}`)
			}
			if !s.oneSBOM || i == 0 {
				result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: inventory}
			}
		}
		if s.sbomForSBOM && unit.Kind == scan.TargetKindSBOM {
			result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: inventory}
		}
		if err := s.match(inventory, unit.Kind, &result); err != nil {
			return nil, err
		}
		report.Results = append(report.Results, result)
	}
	if req.Target.Kind == scan.TargetKindSBOM {
		switch {
		case s.reversed:
			slices.Reverse(report.Results)
		case s.extraResult:
			report.Results = append(report.Results, scan.PlatformResult{Platform: "linux/s390x"})
		case s.unattributed || s.namedSingle:
			// One inventory per artifact: what any part has, the artifact has.
			merged := scan.PlatformResult{}
			if s.namedSingle {
				merged.Platform = report.Results[0].Platform
			}
			for _, result := range report.Results {
				merged.Vulnerabilities = append(merged.Vulnerabilities, result.Vulnerabilities...)
				merged.Other = append(merged.Other, result.Other...)
			}
			report.Results = []scan.PlatformResult{merged}
		}
	}
	if s.attestations && req.Target.Kind == scan.TargetKindOCILayout {
		report.Results = append(report.Results, scan.PlatformResult{Platform: "unknown/unknown"})
	}
	report.FinishedAt = time.Now()
	return report, nil
}

// match reports what the fake database knows about the components of an inventory.
func (s *fakeScanner) match(inventory []byte, kind scan.TargetKind, result *scan.PlatformResult) error {
	var document struct {
		Components []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			PURL    string `json:"purl"`
		} `json:"components"`
	}
	if err := json.Unmarshal(inventory, &document); err != nil {
		return err
	}
	for i, component := range document.Components {
		hash := fnv.New32a()
		_, _ = io.WriteString(hash, component.Name+"@"+component.Version)
		switch hash.Sum32() % 3 {
		case 0:
			if s.forgetful && kind == scan.TargetKindSBOM && len(result.Vulnerabilities) == 0 {
				continue
			}
			score := float64(i%100) / 10
			vulnerability := scan.VulnerabilityFinding{
				PackageName:    component.Name,
				PackageVersion: component.Version,
				PURL:           component.PURL,
				CVE:            fmt.Sprintf("CVE-2026-%04d", hash.Sum32()%10000),
				CVSSScore:      &score,
				RatingSource:   "fake",
				Assessment:     &scan.SourceAssessment{Status: "NEW", UpdatedAt: time.Now(), Raw: jsontext.Value("{ \"state\" : \"NEW\" }")},
			}
			if s.noVersion {
				vulnerability.PackageVersion = ""
			}
			result.Vulnerabilities = append(result.Vulnerabilities, vulnerability)
		case 1:
			if i%7 != 0 {
				continue
			}
			finding := scan.Finding{
				Type: fakeFindingType,
				Data: jsontext.Value(fmt.Sprintf("{\n  \"package_name\": %q,\n  \"key\": %q\n}", component.Name, component.Name+"|fake")),
			}
			if s.undeclared {
				finding.Type = "finding/other"
			}
			if s.arrayData {
				finding.Data = jsontext.Value(`["` + component.Name + `"]`)
			}
			result.Other = append(result.Other, finding)
		}
	}
	return nil
}

func readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func TestRunPassesForAConformingScanner(t *testing.T) {
	fixtures := NewFixtures(t)
	fixtures.Executable = Executable(t)
	Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		return &fakeScanner{tempDir: t.TempDir()}
	}, fixtures)
}

// TestExecutable: what is built is a program for linux/amd64 on every host, and it is
// the same content on every read.
func TestExecutable(t *testing.T) {
	program := Executable(t)
	for range 2 {
		reader, err := program.ReadCloser()
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())

		file, err := elf.NewFile(bytes.NewReader(content))
		require.NoError(t, err)
		require.Equal(t, elf.ET_EXEC, file.Type)
		require.Equal(t, elf.EM_X86_64, file.Machine)
		require.NotNil(t, file.Section(".go.buildinfo"), "a tool finds the module and the Go version of the program here")
	}
}

func TestRunPassesForAScannerThatCannotAttributeFindings(t *testing.T) {
	Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		return &fakeScanner{tempDir: t.TempDir(), unattributed: true}
	}, NewFixtures(t))

	// It really takes the other shape, and the checks that look at the shape accept it.
	scanner := &fakeScanner{tempDir: t.TempDir(), unattributed: true}
	fixtures := NewFixtures(t)
	report := checkSBOMTarget(t, scanner, fixtures)
	require.Len(t, report.Results, 1)
	require.Empty(t, report.Results[0].Platform)
	require.NotEmpty(t, report.Results[0].Vulnerabilities)
	checkRematch(t, scanner, fixtures)

	// A target of one part: one result, with the part's platform or without any.
	one := fixtures.SBOMParts[:1]
	checkSBOMResults(t, one, &scan.Report{Results: []scan.PlatformResult{{Platform: one[0].Platform}}})
	checkSBOMResults(t, one, &scan.Report{Results: []scan.PlatformResult{{}}})
	require.Contains(t, failuresOf(t, func(recorded testingT) {
		checkSBOMResults(recorded, one, &scan.Report{Results: []scan.PlatformResult{{Platform: "linux/s390x"}}})
	}), "must carry the platform of part 0")
}

func TestFixtures(t *testing.T) {
	fixtures := NewFixtures(t)
	require.Len(t, fixtures.SBOMParts, 2)
	require.Less(t, fixtures.SBOMParts[0].Platform, fixtures.SBOMParts[1].Platform, "parts are ordered by platform")

	// The fake finds vulnerabilities and other findings in every fixture: the checks
	// that look at findings have something to look at.
	scanner := &fakeScanner{tempDir: t.TempDir()}
	for _, kind := range []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout} {
		report, err := scanner.Scan(t.Context(), request(capabilities(t, scanner), target(kind, fixtures)))
		require.NoError(t, err)
		require.Len(t, report.Results, 2)
		for _, result := range report.Results {
			require.NotEmpty(t, result.Vulnerabilities, kind)
			require.NotEmpty(t, result.Other, kind)
		}
	}
}

// recorder is a test a check can fail without failing the test that looks at it.
type recorder struct {
	ctx      context.Context
	failures []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}
func (r *recorder) FailNow()                 { runtime.Goexit() }
func (r *recorder) Helper()                  {}
func (r *recorder) Context() context.Context { return r.ctx }

// failuresOf runs check and returns what it reported, "" when it passed.
func failuresOf(t *testing.T, check func(t testingT)) string {
	t.Helper()
	recorded := &recorder{ctx: t.Context()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		check(recorded)
	}()
	<-done
	return strings.Join(recorded.failures, "\n")
}

// TestChecksFail shows that every check of the suite fails for a scanner that breaks
// the rule the check stands for, and passes for one that keeps it.
func TestChecksFail(t *testing.T) {
	fixtures := NewFixtures(t)
	// The fake does not read programs: any content stands for one.
	fixtures.Executable = direct.NewFromBytes([]byte("\x7fELF"))
	tests := []struct {
		name    string
		faulty  fakeScanner
		check   func(t testingT, scanner scan.Scanner, tempDir string)
		wantMsg string
	}{
		{
			name:    "capabilities without a name",
			faulty:  fakeScanner{noName: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkCapabilities(t, s) },
			wantMsg: "a scanner has a name",
		},
		{
			name:    "kinds that are not declared are scanned",
			faulty:  fakeScanner{acceptsEverything: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkUnsupported(t, s, fixtures) },
			wantMsg: "must be refused as unsupported",
		},
		{
			name:    "results of an sbom target in the wrong platform order",
			faulty:  fakeScanner{reversed: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkSBOMTarget(t, s, fixtures) },
			wantMsg: "result 0 must carry the platform of part 0",
		},
		{
			name:    "one result for all sbom parts that names a platform",
			faulty:  fakeScanner{namedSingle: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkSBOMTarget(t, s, fixtures) },
			wantMsg: "covers every part and must not name a platform",
		},
		{
			name:    "a result too many for an sbom target",
			faulty:  fakeScanner{extraResult: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkSBOMTarget(t, s, fixtures) },
			wantMsg: "an sbom target has one result per part, or one result without a platform",
		},
		{
			name:    "matching the sboms of a content scan in one result finds less",
			faulty:  fakeScanner{unattributed: true, forgetful: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkRematch(t, s, fixtures) },
			wantMsg: "must find what the content scan found",
		},
		{
			name:    "a result for the attestation manifest",
			faulty:  fakeScanner{attestations: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkLayoutTarget(t, s, fixtures) },
			wantMsg: "the layout has two images",
		},
		{
			name:    "vulnerability without package version",
			faulty:  fakeScanner{noVersion: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkSBOMTarget(t, s, fixtures) },
			wantMsg: "has no package version",
		},
		{
			name:    "finding of an undeclared type",
			faulty:  fakeScanner{undeclared: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkLayoutTarget(t, s, fixtures) },
			wantMsg: "is of a type the scanner does not declare",
		},
		{
			name:    "finding whose data is not an object",
			faulty:  fakeScanner{arrayData: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkSBOMTarget(t, s, fixtures) },
			wantMsg: "is not a JSON object",
		},
		{
			name:    "finding whose data does not pass the service",
			faulty:  fakeScanner{arrayData: true},
			check:   func(t testingT, s scan.Scanner, tempDir string) { checkService(t, s, fixtures, tempDir) },
			wantMsg: "through the service",
		},
		{
			name:    "matching the sbom of a content scan finds less",
			faulty:  fakeScanner{forgetful: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkRematch(t, s, fixtures) },
			wantMsg: "must find what the content scan found",
		},
		{
			name:    "sbom in the result of an sbom target",
			faulty:  fakeScanner{sbomForSBOM: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkRematch(t, s, fixtures) },
			wantMsg: "the result of an sbom target has no sbom",
		},
		{
			name:    "sbom for only some images",
			faulty:  fakeScanner{oneSBOM: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkRematch(t, s, fixtures) },
			wantMsg: "either every result of a content scan has an sbom or none has",
		},
		{
			name:    "an executable with an empty inventory",
			faulty:  fakeScanner{blind: true},
			check:   func(t testingT, s scan.Scanner, _ string) { checkExecutable(t, s, fixtures) },
			wantMsg: "the inventory of an executable is empty",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conforming := &fakeScanner{tempDir: t.TempDir()}
			require.Empty(t, failuresOf(t, func(recorded testingT) { tt.check(recorded, conforming, t.TempDir()) }),
				"the check must pass for a conforming scanner")

			faulty := tt.faulty
			faulty.tempDir = t.TempDir()
			require.Contains(t, failuresOf(t, func(recorded testingT) { tt.check(recorded, &faulty, t.TempDir()) }), tt.wantMsg)
		})
	}
}

func TestFindingKeys(t *testing.T) {
	result := scan.PlatformResult{
		Vulnerabilities: []scan.VulnerabilityFinding{
			{PackageName: "zlib", PackageVersion: "1.3", CVE: "CVE-2"},
			{PackageName: "openssl", PackageVersion: "3.0", CVE: "CVE-1"},
			{PackageName: "zlib", PackageVersion: "1.3", CVE: "CVE-2", Summary: "the same finding again"},
		},
		Other: []scan.Finding{{Type: "finding/license", Data: jsontext.Value(`{ "license": {"name": "MIT"}, "package_name": "zlib" }`)}},
	}
	require.Equal(t, []string{
		`finding/license|{"license":{"name":"MIT"},"package_name":"zlib"}`,
		"finding/vulnerability|openssl|3.0|CVE-1",
		"finding/vulnerability|zlib|1.3|CVE-2",
	}, findingKeys(t, result), "sorted, without duplicates, independent of how JSON is written")
}
