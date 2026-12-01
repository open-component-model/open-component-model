package ocmaccess_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// noCredentials is a credential graph without credentials.
type noCredentials struct{}

func (noCredentials) Resolve(context.Context, ocmruntime.Identity) (ocmruntime.Typed, error) {
	return nil, credentials.ErrNotFound
}

// newCancelled returns a context that is done.
func newCancelled(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx, cancel
}

// The images a source is asked about: every platform attested, one platform attested,
// none attested.
var (
	covered = []platformImage{{os: "linux", architecture: "amd64", sbom: true}, {os: "linux", architecture: "arm64", sbom: true}}
	partial = []platformImage{{os: "linux", architecture: "amd64", sbom: true}, {os: "linux", architecture: "arm64"}}
	bare    = []platformImage{{os: "linux", architecture: "amd64"}, {os: "linux", architecture: "arm64"}}
)

// preparation is what scan.Prepare makes of a resource in one mode.
type preparation struct {
	mode scan.Mode
	// kind and platforms describe the target, when there is one.
	kind      scan.TargetKind
	platforms []string
	// notAvailable says that the mode cannot be served: there is no SBOM for every platform.
	notAvailable bool
	// incomplete says that the failure names the platforms without SBOM.
	incomplete bool
}

// checkPreparations asserts what the resource becomes in each mode.
func checkPreparations(t *testing.T, source scan.Source, res *descriptor.Resource, wanted ...preparation) {
	t.Helper()
	for _, want := range wanted {
		t.Run("mode "+string(want.mode), func(t *testing.T) {
			target, err := scan.Prepare(t.Context(), source, res, want.mode)
			if want.notAvailable {
				require.ErrorIs(t, err, scan.ErrSBOMNotAvailable)
				require.Equal(t, want.incomplete, errors.Is(err, repository.ErrIncompleteSBOMCoverage), "%v", err)
				if want.incomplete {
					require.ErrorContains(t, err, "linux/arm64", "the platform without SBOM is named")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, want.kind, target.Kind)
			platforms := make([]string, 0, len(target.Parts))
			for _, part := range target.Parts {
				platforms = append(platforms, part.Platform)
			}
			require.Equal(t, want.platforms, platforms)
			if want.kind == scan.TargetKindOCILayout {
				require.Equal(t, []string{"linux/amd64", "linux/arm64"}, platformsOf(t, target.Parts[0].Content),
					"the content of an image is all its platforms, and no attestation")
			}
		})
	}
}

// preparationsOf returns what a resource whose image has the given attestations becomes
// in each mode.
func preparationsOf(image []platformImage) []preparation {
	everyPlatform := []string{"linux/amd64", "linux/arm64"}
	content := preparation{kind: scan.TargetKindOCILayout, platforms: []string{""}}
	sboms := preparation{kind: scan.TargetKindSBOM, platforms: everyPlatform}
	withMode := func(p preparation, mode scan.Mode) preparation {
		p.mode = mode
		return p
	}
	attested := 0
	for _, platform := range image {
		if platform.sbom {
			attested++
		}
	}
	switch attested {
	case len(image):
		return []preparation{
			withMode(content, scan.ModeBinary),
			withMode(sboms, scan.ModeSBOM),
			withMode(sboms, scan.ModeSBOMWithBinaryFallback),
		}
	case 0:
		return []preparation{
			withMode(content, scan.ModeBinary),
			{mode: scan.ModeSBOM, notAvailable: true},
			withMode(content, scan.ModeSBOMWithBinaryFallback),
		}
	default:
		return []preparation{
			withMode(content, scan.ModeBinary),
			{mode: scan.ModeSBOM, notAvailable: true, incomplete: true},
			withMode(content, scan.ModeSBOMWithBinaryFallback),
		}
	}
}

func TestSourceOfLocalResources(t *testing.T) {
	archive := newArchive(t)
	ctx := t.Context()
	store, err := archive.store.StoreForReference(ctx, archive.store.ComponentVersionReference(ctx, app, "1.0.0"))
	require.NoError(t, err)
	component(app, "1.0.0").
		withLocalBlob(t, archive.repo, "manifest", "application/yaml", "kind: ConfigMap").
		withLocalImage("covered", pushImage(t, store, covered...)).
		withLocalImage("partial", pushImage(t, store, partial...)).
		withLocalImage("bare", pushImage(t, store, bare...)).
		publish(t, archive.repo)

	client := newClient(t, nil)
	desc, err := client.Descriptor(ctx, archive.specification(), app, "1.0.0")
	require.NoError(t, err)
	source, err := client.Source(ctx, archive.specification(), desc)
	require.NoError(t, err)

	t.Run("a source needs the descriptor its resources belong to", func(t *testing.T) {
		_, err := client.Source(ctx, archive.specification(), nil)
		require.ErrorContains(t, err, "a descriptor is required")
	})

	t.Run("a local blob is downloaded from the repository", func(t *testing.T) {
		content, err := source.Download(ctx, resource(t, desc, "manifest"))
		require.NoError(t, err)
		require.Equal(t, "kind: ConfigMap", read(t, content))

		sboms, err := source.SBOMs(ctx, resource(t, desc, "manifest"))
		require.NoError(t, err)
		require.Empty(t, sboms, "a blob that is no image has no SBOM attached, which is no failure")
	})

	t.Run("an image is downloaded with every platform", func(t *testing.T) {
		content, err := source.Download(ctx, resource(t, desc, "covered"))
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64"}, platformsOf(t, content))
	})

	t.Run("an image with an SBOM for every platform", func(t *testing.T) {
		sboms, err := source.SBOMs(ctx, resource(t, desc, "covered"))
		require.NoError(t, err)
		platforms := make([]string, 0, len(sboms))
		for _, sbom := range sboms {
			platforms = append(platforms, sbom.Platform.String())
			require.Equal(t, repository.PredicateTypeSPDX, sbom.PredicateType)
		}
		slices.Sort(platforms)
		require.Equal(t, []string{"linux/amd64", "linux/arm64"}, platforms)
		checkPreparations(t, source, resource(t, desc, "covered"), preparationsOf(covered)...)
	})

	t.Run("an image with an SBOM for one platform only", func(t *testing.T) {
		_, err := source.SBOMs(ctx, resource(t, desc, "partial"))
		require.ErrorIs(t, err, repository.ErrIncompleteSBOMCoverage)
		var incomplete *repository.IncompleteSBOMCoverageError
		require.ErrorAs(t, err, &incomplete)
		require.Len(t, incomplete.Missing, 1)
		require.Equal(t, "linux/arm64", incomplete.Missing[0].String())
		checkPreparations(t, source, resource(t, desc, "partial"), preparationsOf(partial)...)
	})

	t.Run("an image without SBOMs", func(t *testing.T) {
		sboms, err := source.SBOMs(ctx, resource(t, desc, "bare"))
		require.NoError(t, err)
		require.Empty(t, sboms)
		checkPreparations(t, source, resource(t, desc, "bare"), preparationsOf(bare)...)
	})
}
