package scantest

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// Fixtures are the inputs the suite scans. Every content is read more than once.
type Fixtures struct {
	// SBOMParts are two SBOM documents of two different platforms, ordered by platform.
	SBOMParts []scan.Part
	// Layout is an OCI image layout as tar with exactly two images and one attestation
	// manifest.
	Layout blob.ReadOnlyBlob
	// Executable is a program as it is the content of a resource of type executable:
	// one file, statically linked, as [Executable] builds one. It is optional: without
	// it the check that needs it is skipped. [NewFixtures] leaves it unset, because a
	// real tool needs a real program and building one takes a compiler.
	Executable blob.ReadOnlyBlob
}

// NewFixtures returns generated fixtures: two CycloneDX inventories and a layout in the
// shape "docker buildx build --sbom=true -o type=oci" writes.
func NewFixtures(tb testing.TB) Fixtures {
	tb.Helper()
	sbom := func(platform string, components int) scan.Part {
		document, err := cyclonedx.StripVulnerabilities(benchdata.CycloneDX(components, 0.2))
		require.NoError(tb, err)
		return scan.Part{
			Platform:  platform,
			MediaType: repository.MediaTypeCycloneDXJSON,
			Content:   direct.NewFromBytes(document, direct.WithMediaType(repository.MediaTypeCycloneDXJSON)),
		}
	}
	var layout bytes.Buffer
	description, err := benchdata.OCILayout(&layout, 2, 0)
	require.NoError(tb, err)
	return Fixtures{
		SBOMParts: []scan.Part{sbom("linux/amd64", 40), sbom("linux/arm64", 60)},
		Layout:    direct.NewFromBytes(layout.Bytes(), direct.WithMediaType(description.MediaType)),
	}
}

// Run checks that the scanners newScanner returns keep the scanner contract. Each check
// is a subtest with a scanner of its own:
//
//   - The capabilities name the scanner and at least one finding type, and a scanner
//     that declares write-back implements [scan.AssessmentWriter].
//   - A target of a kind the scanner does not accept, and of a kind that does not
//     exist, is refused with an error matching [scan.ErrUnsupported].
//   - An sbom target with two parts gives two results that carry the platforms of the
//     parts, in the order of the parts; or, from a scanner that cannot attribute
//     findings to platforms, exactly one result without a platform.
//   - An OCI layout with two images and an attestation manifest gives exactly two
//     results, for two platforms.
//   - Every vulnerability has a package name, a package version and an id; every other
//     finding has a JSON object as data; every finding is of a declared type.
//   - Served by [service.NewHandler] and asked through [service.Client], the scanner
//     answers with the report it returned and the capabilities it declares.
//   - Scanning the SBOMs a content scan returned finds what the content scan found. A
//     stored SBOM is what every later re-check of an artifact matches against, so a
//     difference would open or resolve findings without anything having changed.
//   - A scanner that declares the target kind reference, and accepts layouts, finds in
//     the layout fetched by reference what it finds in the layout as content: the same
//     results, for the same platforms and manifest digests. The suite serves the layout
//     from a registry in the test process (fetchtest), on a loopback address and
//     without TLS: the scanner under test must be made to read such a registry in the
//     clear (fetch.WithPlainHTTP).
//   - A file target that is a program ([Fixtures.Executable]) gives one result; a
//     scanner that takes an inventory of content has at least one component in it. A
//     program is never empty: an empty inventory says that the scanner did not look,
//     and is reported as a successful scan of something without findings.
//
// Checks that need a target kind the scanner does not accept are skipped. What a scanner
// that writes assessments back has to keep beyond this is checked by [RunWriter].
func Run(t *testing.T, newScanner func(t *testing.T) scan.Scanner, f Fixtures) {
	t.Helper()
	require.Len(t, f.SBOMParts, 2, "fixtures need two sbom parts")
	require.NotNil(t, f.Layout, "fixtures need a layout")

	t.Run("capabilities", func(t *testing.T) {
		checkCapabilities(t, newScanner(t))
	})
	t.Run("unsupported target kinds", func(t *testing.T) {
		checkUnsupported(t, newScanner(t), f)
	})
	t.Run("sbom target", func(t *testing.T) {
		scanner := newScanner(t)
		if !capabilities(t, scanner).AcceptsTarget(scan.TargetKindSBOM) {
			t.Skip("the scanner does not accept sbom targets")
		}
		checkSBOMTarget(t, scanner, f)
	})
	t.Run("oci layout target", func(t *testing.T) {
		scanner := newScanner(t)
		if !capabilities(t, scanner).AcceptsTarget(scan.TargetKindOCILayout) {
			t.Skip("the scanner does not accept oci_layout targets")
		}
		checkLayoutTarget(t, scanner, f)
	})
	t.Run("service round trip", func(t *testing.T) {
		checkService(t, newScanner(t), f, t.TempDir())
	})
	t.Run("sbom of a content scan gives the findings of the content scan", func(t *testing.T) {
		scanner := newScanner(t)
		declared := capabilities(t, scanner)
		if !declared.AcceptsTarget(scan.TargetKindOCILayout) || !declared.AcceptsTarget(scan.TargetKindSBOM) {
			t.Skip("the scanner does not accept both oci_layout and sbom targets")
		}
		checkRematch(t, scanner, f)
	})
	t.Run("file target of an executable", func(t *testing.T) {
		scanner := newScanner(t)
		if f.Executable == nil || !capabilities(t, scanner).AcceptsTarget(scan.TargetKindFile) {
			t.Skip("the fixtures have no executable, or the scanner does not accept file targets")
		}
		checkExecutable(t, scanner, f)
	})
	t.Run("reference target", func(t *testing.T) {
		scanner := newScanner(t)
		declared := capabilities(t, scanner)
		if !declared.FetchesByReference() || !declared.AcceptsTarget(scan.TargetKindOCILayout) {
			t.Skip("the scanner does not fetch by reference, or accepts no oci_layout targets")
		}
		registry := fetchtest.NewRegistry(t)
		root := registry.AddLayoutBlob("scantest/image", f.Layout)
		checkReferenceTarget(t, scanner, f, &scan.Reference{OCI: registry.Host() + "/scantest/image@" + root})
	})
}

// testingT is what a check needs of a test. The suite's own tests pass a recorder to
// see a check fail.
type testingT interface {
	require.TestingT
	Helper()
	Context() context.Context
}
