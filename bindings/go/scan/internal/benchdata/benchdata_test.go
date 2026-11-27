package benchdata_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

func TestCycloneDX(t *testing.T) {
	r := require.New(t)

	const components = 1000
	doc := benchdata.CycloneDX(components, 0.2)
	r.Equal(doc, benchdata.CycloneDX(components, 0.2), "the same arguments give the same document")
	r.NotEqual(doc, benchdata.CycloneDX(components, 0.3))

	var parsed struct {
		BOMFormat  string `json:"bomFormat"`
		Components []struct {
			BOMRef string `json:"bom-ref"`
			Type   string `json:"type"`
		} `json:"components"`
		Vulnerabilities []struct {
			ID      string `json:"id"`
			Affects []struct {
				Ref string `json:"ref"`
			} `json:"affects"`
		} `json:"vulnerabilities"`
	}
	r.NoError(json.Unmarshal(doc, &parsed))
	r.Equal("CycloneDX", parsed.BOMFormat)
	r.Len(parsed.Components, components+1, "the packages and the operating system")

	vulns := benchdata.Vulnerabilities(components, 0.2)
	r.Equal(200, vulns)
	r.Len(parsed.Vulnerabilities, vulns)
	ids := map[string]struct{}{}
	affected, affectedByUnrated := 0, 0
	for i, v := range parsed.Vulnerabilities {
		ids[v.ID] = struct{}{}
		affected += len(v.Affects)
		if (i+1)%benchdata.UnratedEvery == 0 {
			affectedByUnrated += len(v.Affects)
		}
	}
	r.Len(ids, vulns, "ids are unique")
	r.Equal(vulns+vulns/benchdata.SecondAffectedEvery, affected)

	// What the document promises is what the parser finds.
	findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(doc))
	r.NoError(err)
	unrated := vulns / benchdata.UnratedEvery
	r.Equal(unrated, skipped)
	unscored := 0
	for _, f := range findings {
		if f.CVSSScore == nil {
			unscored++
			r.Equal("HIGH", f.Severity)
		} else {
			r.Equal("nvd", f.RatingSource)
		}
	}
	r.Positive(unscored)
	r.Positive(skipped)
	r.Len(findings, affected-affectedByUnrated)

	t.Run("an average component and vulnerability have the size of real output", func(t *testing.T) {
		r := require.New(t)
		withoutVulnerabilities := benchdata.CycloneDX(components, 0)
		perComponent := len(withoutVulnerabilities) / components
		perVulnerability := (len(doc) - len(withoutVulnerabilities)) / vulns
		// Trivy 0.76.2: about 1.1 KiB per component, 3 to 8 KiB per vulnerability.
		r.InDelta(1100, perComponent, 300)
		r.InDelta(4500, perVulnerability, 1500)
	})

	t.Run("no components", func(t *testing.T) {
		r := require.New(t)
		findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(benchdata.CycloneDX(0, 0.2)))
		r.NoError(err)
		r.Empty(findings)
		r.Zero(skipped)
	})
}

func TestOCILayout(t *testing.T) {
	r := require.New(t)

	var first, second bytes.Buffer
	described, err := benchdata.OCILayout(&first, 2, 1)
	r.NoError(err)
	again, err := benchdata.OCILayout(&second, 2, 1)
	r.NoError(err)
	r.Equal(described, again)
	r.Equal(first.Bytes(), second.Bytes(), "the same arguments give the same layout")

	r.Equal(layout.MediaTypeOCIImageLayoutTarV1, described.MediaType)
	r.Equal([]string{"linux/amd64", "linux/arm64"}, []string{described.Images[0].Platform, described.Images[1].Platform})
	r.Len(described.Attestations, 1)

	// Every blob is stored under its digest.
	files := map[string][]byte{}
	tr := tar.NewReader(&first)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		r.NoError(err)
		if header.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		r.NoError(err)
		files[header.Name] = data
		if name, ok := strings.CutPrefix(header.Name, "blobs/sha256/"); ok {
			sum := sha256.Sum256(data)
			r.Equal(name, hex.EncodeToString(sum[:]))
		}
	}
	blob := func(digest string) []byte {
		data, ok := files["blobs/sha256/"+strings.TrimPrefix(digest, "sha256:")]
		r.True(ok, "blob %s", digest)
		return data
	}
	r.JSONEq(`{"imageLayoutVersion":"1.0.0"}`, string(files["oci-layout"]))

	// index.json refers to one image index, as buildx writes it.
	var top, index ociImageSpecV1.Index
	r.NoError(json.Unmarshal(files["index.json"], &top))
	r.Len(top.Manifests, 1)
	r.Equal(ociImageSpecV1.MediaTypeImageIndex, top.Manifests[0].MediaType)
	r.Equal(described.Index, top.Manifests[0].Digest.String())
	r.NoError(json.Unmarshal(blob(described.Index), &index))
	r.Len(index.Manifests, 3)

	layers := map[string]struct{}{}
	for i, image := range described.Images {
		descriptor := index.Manifests[i]
		r.Equal(image.Digest, descriptor.Digest.String())
		r.Equal(image.Platform, descriptor.Platform.OS+"/"+descriptor.Platform.Architecture)

		var manifest ociImageSpecV1.Manifest
		r.NoError(json.Unmarshal(blob(image.Digest), &manifest))
		var config ociImageSpecV1.Image
		r.NoError(json.Unmarshal(blob(manifest.Config.Digest.String()), &config))
		r.Equal(descriptor.Platform.Architecture, config.Architecture)
		r.Len(manifest.Layers, 1)
		r.Equal(manifest.Layers[0].Digest, config.RootFS.DiffIDs[0])

		// The layer is a tar holding the megabyte asked for.
		layer := blob(manifest.Layers[0].Digest.String())
		r.Len(layer, int(manifest.Layers[0].Size))
		layers[manifest.Layers[0].Digest.String()] = struct{}{}
		sizes := map[string]int64{}
		lr := tar.NewReader(bytes.NewReader(layer))
		for {
			header, err := lr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			r.NoError(err)
			sizes[header.Name] = header.Size
		}
		r.Equal(int64(1<<20), sizes["data.bin"])
		r.Contains(sizes, "etc/os-release")
	}
	r.Len(layers, 2, "every platform has a layer of its own")

	attestation := index.Manifests[2]
	r.Equal(described.Attestations[0], attestation.Digest.String())
	r.Equal("unknown", attestation.Platform.OS)
	r.Equal("unknown", attestation.Platform.Architecture)
	r.Equal("attestation-manifest", attestation.Annotations["vnd.docker.reference.type"])
	r.Equal(described.Images[0].Digest, attestation.Annotations["vnd.docker.reference.digest"])
	var manifest ociImageSpecV1.Manifest
	r.NoError(json.Unmarshal(blob(attestation.Digest.String()), &manifest))
	r.Len(manifest.Layers, 1)
	r.Equal("application/vnd.in-toto+json", manifest.Layers[0].MediaType)
	r.Equal("https://spdx.dev/Document", manifest.Layers[0].Annotations["in-toto.io/predicate-type"])
	r.Contains(string(blob(manifest.Layers[0].Digest.String())), `"spdxVersion":"SPDX-2.3"`)
}

func TestOCILayout_Arguments(t *testing.T) {
	r := require.New(t)

	described, err := benchdata.OCILayout(io.Discard, benchdata.MaxPlatforms, 0)
	r.NoError(err)
	r.Len(described.Images, benchdata.MaxPlatforms)
	platforms := map[string]struct{}{}
	digests := map[string]struct{}{}
	for _, image := range described.Images {
		platforms[image.Platform] = struct{}{}
		digests[image.Digest] = struct{}{}
	}
	r.Len(platforms, benchdata.MaxPlatforms)
	r.Len(digests, benchdata.MaxPlatforms)
	r.Contains(platforms, "linux/arm/v7")

	for _, platforms := range []int{0, -1, benchdata.MaxPlatforms + 1} {
		_, err := benchdata.OCILayout(io.Discard, platforms, 0)
		r.ErrorContains(err, "platforms must be between")
	}
	_, err = benchdata.OCILayout(io.Discard, 1, -1)
	r.ErrorContains(err, "layerMiB must not be negative")
}
