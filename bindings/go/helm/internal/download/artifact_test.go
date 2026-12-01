package download

import (
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// TestCopyOCIChart checks that CopyOCIChart refuses a source that is not a helm chart before
// it writes anything, so an image or an index is never copied as a chart, and that a layer
// whose bytes differ from its digest fails the copy.
func TestCopyOCIChart(t *testing.T) {
	chartConfig := []byte(`{"apiVersion":"v2","name":"mychart","version":"0.1.0"}`)
	tests := []struct {
		name              string
		ref               string // path and tag after the host; empty means charts/mychart:0.1.0
		manifestMediaType string // empty means an OCI image manifest
		configMediaType   string // empty means the helm config media type
		config            []byte // empty means chartConfig
		servedLayer       []byte // empty means the layer the manifest lists
		configNotFound    bool   // the registry answers 404 for the config blob
		wantErr           string
		// leavesFile marks a failure after the layout file was created; the caller
		// removes it, not CopyOCIChart.
		leavesFile bool
	}{
		{name: "a helm chart is copied"},
		{name: "a reference without tag or digest fails", ref: "charts/mychart", wantErr: "has neither a tag nor a digest"},
		{name: "an image index fails", manifestMediaType: ociImageSpecV1.MediaTypeImageIndex, wantErr: "not a helm chart manifest"},
		{name: "an OCI image config fails", configMediaType: ociImageSpecV1.MediaTypeImageConfig, wantErr: "has config media type"},
		{name: "a config without version fails", config: []byte(`{"apiVersion":"v2","name":"mychart"}`), wantErr: "has no name or no version"},
		{name: "a config that is not JSON fails", config: []byte("not json"), wantErr: "error decoding helm chart config"},
		{name: "a missing config fails", configNotFound: true, wantErr: "error fetching helm chart config"},
		// Same size as the listed layer, so only the digest check can catch it.
		{name: "a layer that differs from its digest fails", servedLayer: []byte("CHART"), wantErr: "mismatched digest", leavesFile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			ref, config := tt.ref, tt.config
			if ref == "" {
				ref = "charts/mychart:0.1.0"
			}
			if config == nil {
				config = chartConfig
			}
			srv := newManifestRegistry(t, "charts/mychart", "0.1.0", tt.manifestMediaType, tt.configMediaType, config, tt.servedLayer)
			if tt.configNotFound {
				inner, configPath := srv, "/v2/charts/mychart/blobs/"+godigest.FromBytes(config).String()
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path == configPath {
						http.NotFound(w, req)
						return
					}
					inner.Config.Handler.ServeHTTP(w, req)
				}))
				t.Cleanup(srv.Close)
			}
			path := filepath.Join(t.TempDir(), "chart.tar.gz")

			chart, err := CopyOCIChart(t.Context(), "oci://"+strings.TrimPrefix(srv.URL, "http://")+"/"+ref, "", nil, plainHTTPConfig(), path)
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				if !tt.leavesFile {
					r.NoFileExists(path, "a rejected source leaves no layout behind")
				}
				return
			}
			r.NoError(err)
			r.Equal("mychart", chart.Name)
			r.Equal("0.1.0", chart.Version)
			r.FileExists(path)
		})
	}
}

// TestCopyOCIChartUsesHelmLogin checks that without OCM credentials CopyOCIChart logs in
// as Helm's registry client does: with the helm registry login, else the docker login.
func TestCopyOCIChartUsesHelmLogin(t *testing.T) {
	tests := []struct {
		name       string
		configFile func(helmHome, dockerHome string) string
	}{
		{name: "helm registry login", configFile: func(helmHome, _ string) string {
			return filepath.Join(helmHome, "registry", "config.json")
		}},
		{name: "docker login", configFile: func(_, dockerHome string) string {
			return filepath.Join(dockerHome, "config.json")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			inner := newManifestRegistry(t, "charts/mychart", "0.1.0", "", "", []byte(`{"apiVersion":"v2","name":"mychart","version":"0.1.0"}`), nil)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if u, p, ok := req.BasicAuth(); !ok || u != "user" || p != "pass" {
					w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				inner.Config.Handler.ServeHTTP(w, req)
			}))
			t.Cleanup(srv.Close)
			host := strings.TrimPrefix(srv.URL, "http://")

			helmHome, dockerHome := t.TempDir(), t.TempDir()
			t.Setenv("HELM_CONFIG_HOME", helmHome)
			t.Setenv("DOCKER_CONFIG", dockerHome)
			configFile := tt.configFile(helmHome, dockerHome)
			r.NoError(os.MkdirAll(filepath.Dir(configFile), 0o700))
			login := base64.StdEncoding.EncodeToString([]byte("user:pass"))
			r.NoError(os.WriteFile(configFile, []byte(`{"auths":{"`+host+`":{"auth":"`+login+`"}}}`), 0o600))

			chart, err := CopyOCIChart(t.Context(), "oci://"+host+"/charts/mychart:0.1.0", "", nil, plainHTTPConfig(), filepath.Join(t.TempDir(), "chart.tar.gz"))
			r.NoError(err)
			r.Equal("mychart", chart.Name)
		})
	}
}

// newManifestRegistry serves one manifest at repo:tag over plain HTTP, with the given manifest
// media type (an OCI image manifest when empty) and a config of the given media type (the helm
// config media type when empty). The manifest lists one layer; the registry serves servedLayer
// for its digest, or the layer itself when servedLayer is nil. A blob response names the
// requested digest, as a registry serving tampered content would.
func newManifestRegistry(t *testing.T, repo, tag, manifestMediaType, configMediaType string, config, servedLayer []byte) *httptest.Server {
	t.Helper()
	if manifestMediaType == "" {
		manifestMediaType = ociImageSpecV1.MediaTypeImageManifest
	}
	if configMediaType == "" {
		configMediaType = registry.ConfigMediaType
	}
	layer := []byte("chart")
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: manifestMediaType,
		Config:    ociImageSpecV1.Descriptor{MediaType: configMediaType, Digest: godigest.FromBytes(config), Size: int64(len(config))},
		Layers:    []ociImageSpecV1.Descriptor{{MediaType: registry.ChartLayerMediaType, Digest: godigest.FromBytes(layer), Size: int64(len(layer))}},
	}, runtime.JSONOptions)
	require.NoError(t, err)
	if servedLayer == nil {
		servedLayer = layer
	}
	blobs := map[string][]byte{godigest.FromBytes(config).String(): config, godigest.FromBytes(layer).String(): servedLayer}
	manifests := map[string][]byte{tag: manifest, godigest.FromBytes(manifest).String(): manifest}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		rest, ok := strings.CutPrefix(req.URL.Path, "/v2/"+repo+"/")
		if !ok {
			http.NotFound(w, req)
			return
		}
		var data []byte
		var dgst string
		mediaType := "application/octet-stream"
		if ref, isManifest := strings.CutPrefix(rest, "manifests/"); isManifest {
			data, mediaType = manifests[ref], manifestMediaType
			dgst = godigest.FromBytes(data).String()
		} else if ref, isBlob := strings.CutPrefix(rest, "blobs/"); isBlob {
			data, dgst = blobs[ref], ref
		}
		if data == nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Docker-Content-Digest", dgst)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if req.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}
