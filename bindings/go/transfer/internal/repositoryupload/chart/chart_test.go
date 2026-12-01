package chart

import (
	"archive/tar"
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/blob/verified"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// chartLayout returns the OCI layout (as GetLocalResource and DownloadResource hand out OCI
// artifacts) of a helm chart OCI artifact with the config media type and chart.
func chartLayout(t *testing.T, configMediaType string, chart []byte) blob.ReadOnlyBlob {
	t.Helper()
	ctx := t.Context()
	store := memory.New()
	push := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
		require.NoError(t, store.Push(ctx, desc, bytes.NewReader(data)))
		return desc
	}
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    push(configMediaType, []byte(`{"name":"mychart","version":"0.1.0","apiVersion":"v2"}`)),
		Layers:    []ocispec.Descriptor{push(registry.ChartLayerMediaType, chart), push(registry.ProvLayerMediaType, []byte("prov"))},
	}, runtime.JSONOptions)
	require.NoError(t, err)
	b, err := ocitar.CopyToOCILayoutInMemory(ctx, store, push(ocispec.MediaTypeImageManifest, manifest), ocitar.CopyToOCILayoutOptions{})
	require.NoError(t, err)
	return b
}

func TestLocate(t *testing.T) {
	chartTGZ, err := os.ReadFile("../../../../helm/testdata/mychart-0.1.0.tgz")
	require.NoError(t, err)
	var helmTar bytes.Buffer
	tw := tar.NewWriter(&helmTar)
	for _, f := range []struct {
		name string
		data []byte
	}{{"mychart-0.1.0.tgz.prov", []byte("provenance")}, {"mychart-0.1.0.tgz", chartTGZ}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0o644}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	// The helm resource repository packs the chart before its .prov; a .prov of another chart
	// is not taken.
	var chartFirstTar bytes.Buffer
	tw = tar.NewWriter(&chartFirstTar)
	for _, f := range []struct {
		name string
		data []byte
	}{{"mychart-0.1.0.tgz", chartTGZ}, {"mychart-0.1.0.tgz.prov", []byte("chart provenance")}, {"other-1.0.0.tgz.prov", []byte("other")}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0o644}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	fromBytes := func(data []byte) blob.ReadOnlyBlob {
		return inmemory.New(bytes.NewReader(data), inmemory.WithSize(int64(len(data))))
	}
	// A tar whose content continues well past the chart, so locating the chart reads only a
	// prefix of it.
	var paddedTar bytes.Buffer
	tw = tar.NewWriter(&paddedTar)
	for _, f := range []struct {
		name string
		data []byte
	}{{"mychart-0.1.0.tgz", chartTGZ}, {"padding", bytes.Repeat([]byte{'x'}, 64<<10)}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0o644}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	// verifiedBytes rejects a partial read on Close, as sources verifying their content do.
	verifiedBytes := func(data []byte) blob.ReadOnlyBlob {
		return verified.New(fromBytes(data), verified.Metadata{Digest: digest.FromBytes(data), Size: int64(len(data))})
	}
	// tarWithProv builds a helm downloader tar whose .prov holds prov, to test the bound on
	// the .prov read into memory.
	tarWithProv := func(t *testing.T, prov []byte) blob.ReadOnlyBlob {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, f := range []struct {
			name string
			data []byte
		}{{"mychart-0.1.0.tgz", chartTGZ}, {"mychart-0.1.0.tgz.prov", prov}} {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0o644}))
			_, err := tw.Write(f.data)
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		return fromBytes(buf.Bytes())
	}
	provOfMaxSize := bytes.Repeat([]byte{'p'}, maxProvSize)

	tests := []struct {
		name        string
		content     func(t *testing.T) blob.ReadOnlyBlob
		mediaType   string
		want        []byte
		wantProv    []byte // nil: no .prov located
		wantFromOCI bool
		wantErr     string
	}{
		{
			name:    "packaged chart as is",
			content: func(*testing.T) blob.ReadOnlyBlob { return fromBytes(chartTGZ) },
			want:    chartTGZ,
		},
		{
			name:     "first .tgz of a helm downloader tar and its .prov",
			content:  func(*testing.T) blob.ReadOnlyBlob { return fromBytes(helmTar.Bytes()) },
			want:     chartTGZ,
			wantProv: []byte("provenance"),
		},
		{
			name:     "chart followed by its .prov in a verified source",
			content:  func(*testing.T) blob.ReadOnlyBlob { return verifiedBytes(chartFirstTar.Bytes()) },
			want:     chartTGZ,
			wantProv: []byte("chart provenance"),
		},
		{
			name:    "chart in a verified source read only in part to locate it",
			content: func(*testing.T) blob.ReadOnlyBlob { return verifiedBytes(paddedTar.Bytes()) },
			want:    chartTGZ,
		},
		{
			name: ".prov of exactly the size limit",
			content: func(t *testing.T) blob.ReadOnlyBlob {
				t.Helper()
				return tarWithProv(t, provOfMaxSize)
			},
			want:     chartTGZ,
			wantProv: provOfMaxSize,
		},
		{
			name: ".prov larger than the size limit",
			content: func(t *testing.T) blob.ReadOnlyBlob {
				t.Helper()
				return tarWithProv(t, bytes.Repeat([]byte{'p'}, maxProvSize+1))
			},
			wantErr: "provenance file mychart-0.1.0.tgz.prov is larger than 1048576 bytes",
		},
		{
			name: "chart layer of a helm chart OCI layout",
			content: func(t *testing.T) blob.ReadOnlyBlob {
				t.Helper()
				return chartLayout(t, registry.ConfigMediaType, chartTGZ)
			},
			mediaType:   layout.MediaTypeOCIImageLayoutTarGzipV1,
			want:        chartTGZ,
			wantFromOCI: true,
		},
		{
			name: "OCI layout of an artifact that is no helm chart",
			content: func(t *testing.T) blob.ReadOnlyBlob {
				t.Helper()
				return chartLayout(t, ocispec.MediaTypeImageConfig, chartTGZ)
			},
			mediaType: layout.MediaTypeOCIImageLayoutTarGzipV1,
			wantErr:   `is not a helm chart: config media type "` + ocispec.MediaTypeImageConfig + `"`,
		},
		{
			name:    "content that is no chart",
			content: func(*testing.T) blob.ReadOnlyBlob { return fromBytes([]byte("not a chart")) },
			wantErr: "neither a packaged helm chart, a tar containing one, nor a helm chart OCI artifact",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			chart, prov, fromOCI, err := Locate(t.Context(), tc.content(t), tc.mediaType, runtime.Identity{"name": "mychart"})
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantFromOCI, fromOCI)
			// The located chart holds no open stream, so it can be read more than once.
			for range 2 {
				rc, err := chart.ReadCloser()
				r.NoError(err)
				got, err := io.ReadAll(rc)
				r.NoError(errors.Join(err, rc.Close()))
				r.Equal(tc.want, got)
			}
			if tc.wantProv == nil {
				r.Nil(prov)
			} else {
				r.NotNil(prov)
				rc, err := prov.ReadCloser()
				r.NoError(err)
				got, err := io.ReadAll(rc)
				r.NoError(errors.Join(err, rc.Close()))
				r.Equal(tc.wantProv, got)
				d, known := prov.(blob.DigestAware).Digest()
				r.True(known, "the .prov digest is known up front")
				r.Equal(digest.FromBytes(tc.wantProv).String(), d)
			}
			if tc.wantFromOCI {
				d, known := chart.(blob.DigestAware).Digest()
				r.True(known, "the chart layer digest is known up front")
				r.Equal(digest.FromBytes(chartTGZ).String(), d)
			}
		})
	}
}

func TestLocate_DeclaredChartIsNotRead(t *testing.T) {
	r := require.New(t)
	opened := 0
	content := blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
		opened++
		return io.NopCloser(bytes.NewReader([]byte("chart"))), nil
	})
	chart, prov, fromOCI, err := Locate(t.Context(), content, registry.ChartLayerMediaType, runtime.Identity{"name": "mychart"})
	r.NoError(err)
	r.False(fromOCI)
	r.Nil(prov)
	r.Zero(opened, "a declared packaged chart needs no probe")
	r.NotNil(chart)
}
