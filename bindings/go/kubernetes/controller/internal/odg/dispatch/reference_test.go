package dispatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// The login of the service at the registry of these tests: values that are recognised
// wherever they turn up. They must never be part of anything a scanner is given, or of
// what the service says about a scan.
const (
	serviceUser   = "marker-user-of-the-service"
	serviceSecret = "marker-login-of-the-service-that-no-scanner-sees"
)

// requireNoLogin checks that text holds nothing of the login of the service.
func requireNoLogin(t *testing.T, text string) {
	t.Helper()
	require.NotContains(t, text, serviceSecret)
	require.NotContains(t, text, serviceUser)
	require.NotContains(t, text, base64.StdEncoding.EncodeToString([]byte(serviceUser+":"+serviceSecret)))
}

// servedImage puts a one-platform image into a registry as team/app and returns the
// digest of its manifest.
func servedImage(t *testing.T, registry *fetchtest.Registry) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "layout")
	writer, err := ocilayout.Create(dir)
	require.NoError(t, err)
	write := func(mediaType string, raw []byte) ociImageSpecV1.Descriptor {
		desc := ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
		require.NoError(t, writer.WriteBlob(desc, bytes.NewReader(raw)))
		return desc
	}
	document := func(mediaType string, value any) ociImageSpecV1.Descriptor {
		raw, err := json.Marshal(value, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return write(mediaType, raw)
	}
	layer := write(ociImageSpecV1.MediaTypeImageLayer, []byte("the layer of the image"))
	config := document(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
		"architecture": "amd64", "os": "linux", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{layer.Digest.String()}},
	})
	manifest := document(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config: config, Layers: []ociImageSpecV1.Descriptor{layer},
	})
	require.NoError(t, writer.SetRoot(manifest))
	require.NoError(t, writer.Close())
	return registry.AddLayout("team/app", dir)
}

// accessTo returns the client of a service that reads the registry in the clear, with
// the login of the service when login is set, and a repository specification.
func accessTo(t *testing.T, registry *fetchtest.Registry, login bool) (*ocmaccess.Client, []byte) {
	t.Helper()
	host, port, _ := strings.Cut(registry.Host(), ":")
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n" +
		fmt.Sprintf("  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", registry.Host())
	if login {
		document += fmt.Sprintf("  - type: credentials.config.ocm.software/v1\n    consumers:\n      - identity:\n          type: OCIRegistry\n          hostname: %q\n          port: %q\n"+
			"        credentials:\n          - type: Credentials/v1\n            properties:\n              username: %q\n              password: %q\n",
			host, port, serviceUser, serviceSecret)
	}
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(document), &cfg), document)
	plugins, err := ocmplugins.NewPluginManager(t.Context(), &cfg, slog.Default(), ocmplugins.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	graph, err := ocmplugins.NewCredentialGraph(t.Context(), &cfg, plugins)
	require.NoError(t, err)
	client, err := ocmaccess.New(ocmaccess.Options{Config: &cfg, Plugins: plugins, Credentials: graph})
	require.NoError(t, err)
	return client, fmt.Appendf(nil, `{"type":"CommonTransportFormat/v1","filePath":%q,"accessMode":"readwrite"}`, t.TempDir())
}

// counting is a scan source that counts how often content is downloaded from it.
type counting struct {
	content   blob.ReadOnlyBlob
	downloads int
}

func (c *counting) Download(context.Context, *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	c.downloads++
	return c.content, nil
}

func (c *counting) SBOMs(context.Context, *descriptor.Resource) ([]repository.SBOM, error) {
	return nil, nil
}

// counted is a dispatcher that does nothing but count how content gets to scanners,
// and what it counted.
type counted struct {
	*Dispatcher
	reader *sdkmetric.ManualReader
}

func newCounted(t *testing.T) *counted {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { assert.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context()))) })
	fetches, err := provider.Meter("test").Int64Counter(telemetry.MetricScanFetches)
	require.NoError(t, err)
	return &counted{Dispatcher: &Dispatcher{metrics: &metrics{fetches: fetches}}, reader: reader}
}

// points returns what the counter of fetches holds: per set of attributes, written as
// "scanner/fetch/reason", the count.
func (c *counted) points(t *testing.T) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, c.reader.Collect(t.Context(), &collected))
	points := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			require.Equal(t, telemetry.MetricScanFetches, instrument.Name)
			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range sum.DataPoints {
				require.Equal(t, 3, point.Attributes.Len(), "scanner, fetch and reason, and nothing that grows with the inventory")
				scanner, _ := point.Attributes.Value(telemetry.AttrScanner)
				mode, _ := point.Attributes.Value(telemetry.AttrFetch)
				reason, _ := point.Attributes.Value(telemetry.AttrReason)
				points[scanner.AsString()+"/"+mode.AsString()+"/"+reason.AsString()] = point.Value
			}
		}
	}
	return points
}

// captureLog makes what is logged while the test runs readable.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}

var fetchingKinds = []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile, scan.TargetKindReference}

// TestReferring: what a scanner that is configured to fetch is given for a content
// task, what the details of the scan say about it and how it is counted, per outcome.
func TestReferring(t *testing.T) {
	otherDigest := digest.FromString("the image as the tar archive it was downloaded as").String()
	tests := []struct {
		name string
		auth fetchtest.Auth
		// shape is what the token service of the registry hands out.
		shape fetchtest.TokenShape
		// login says that the service has a login for the registry.
		login bool
		// kinds are the target kinds the scanner declares.
		kinds []scan.TargetKind
		// unrecorded says that the artifact of the task is identified by the hash of
		// its downloaded content.
		unrecorded bool
		// byTag names the image by a tag.
		byTag bool

		// wantReason is why the content is handed over, telemetry.ReasonEligible when
		// the scanner is told where it is.
		wantReason string
		wantToken  bool
	}{
		{name: "a token of the registry for pulling the repository", auth: fetchtest.AuthToken, login: true, kinds: fetchingKinds, wantReason: telemetry.ReasonEligible, wantToken: true},
		{name: "a registry anybody reads", auth: fetchtest.AuthNone, kinds: fetchingKinds, wantReason: telemetry.ReasonEligible},
		{name: "a public repository, the service has a login", auth: fetchtest.AuthNone, login: true, kinds: fetchingKinds, wantReason: telemetry.ReasonEligible},
		{name: "the scanner does not declare that it fetches", auth: fetchtest.AuthToken, login: true, kinds: []scan.TargetKind{scan.TargetKindOCILayout}, wantReason: telemetry.ReasonScanner},
		{name: "the scanner declares no target kinds", auth: fetchtest.AuthToken, login: true, wantReason: telemetry.ReasonScanner},
		{name: "the artifact is identified by the hash of its downloaded content", auth: fetchtest.AuthToken, login: true, kinds: fetchingKinds, unrecorded: true, wantReason: ocmaccess.ReasonDigest},
		{name: "the image is named by a tag", auth: fetchtest.AuthToken, login: true, kinds: fetchingKinds, unrecorded: true, byTag: true, wantReason: ocmaccess.ReasonDigest},
		{name: "the registry only knows the login itself", auth: fetchtest.AuthBasic, login: true, kinds: fetchingKinds, wantReason: ocmaccess.ReasonStaticLogin},
		{name: "the token says nothing about itself", auth: fetchtest.AuthToken, shape: fetchtest.TokenOpaque, login: true, kinds: fetchingKinds, wantReason: ocmaccess.ReasonToken},
		{name: "the token allows more than pulling", auth: fetchtest.AuthToken, shape: fetchtest.TokenWide, login: true, kinds: fetchingKinds, wantReason: ocmaccess.ReasonToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := captureLog(t)
			registry := fetchtest.NewRegistry(t, fetchtest.WithAuth(tt.auth, serviceUser, serviceSecret), fetchtest.WithTokens(tt.shape, 5*time.Minute))
			manifest := servedImage(t, registry)
			client, repository := accessTo(t, registry, tt.login)

			res := &descriptor.Resource{
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: "1.0.0"}},
				Type:        "ociImage", Relation: descriptor.ExternalRelation,
				Access: &ociaccessv1.OCIImage{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), ImageReference: registry.Host() + "/team/app@" + manifest},
			}
			artifact := manifest
			switch {
			case tt.byTag:
				res.Access = &ociaccessv1.OCIImage{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), ImageReference: registry.Host() + "/team/app:1.0.0"}
				artifact = otherDigest
			case tt.unrecorded:
				artifact = otherDigest
			default:
				res.Digest = &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: strings.TrimPrefix(manifest, "sha256:")}
			}
			desc := &descriptor.Descriptor{Component: descriptor.Component{
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "example.org/app", Version: "1.0.0"}},
				Resources:     []descriptor.Resource{*res},
			}}

			d := newCounted(t)
			r := &run{
				task: &store.Task{ID: 7, Kind: store.TaskContent, Scanner: "fetcher", Digest: artifact, ArtifactID: new(int64(11))}, ctx: t.Context(),
				capabilities: scan.Capabilities{Name: "fetcher", TargetKinds: tt.kinds},
			}
			source := &counting{content: inmemory.New(strings.NewReader("an image as a tar"), inmemory.WithMediaType(layout.MediaTypeOCIImageLayoutTarV1))}
			spooled := &spool{source: source, root: t.TempDir()}
			t.Cleanup(spooled.remove)

			target, err := scan.Prepare(t.Context(), &referring{spool: spooled, run: r, ocm: client, desc: desc, repository: repository}, res, scan.ModeBinary)
			require.NoError(t, err)
			require.NotNil(t, r.fetch, "what was decided is kept on the run")
			d.decided(r)

			details := map[string]string{}
			require.NoError(t, json.Unmarshal(fetchDetails(r), &details))
			require.Equal(t, r.fetch.details(), details)
			require.Equal(t, tt.wantReason, r.fetch.reason)

			if tt.wantReason != telemetry.ReasonEligible {
				require.Equal(t, scan.TargetKindOCILayout, target.Kind, "the content is handed over")
				require.Nil(t, target.Parts[0].Reference)
				require.Equal(t, 1, source.downloads)
				require.Equal(t, telemetry.FetchContent, details[DetailFetch])
				require.True(t, strings.HasPrefix(details[DetailFetchFallback], tt.wantReason+": "), details[DetailFetchFallback])
				require.Len(t, details, 2)
				require.Equal(t, map[string]int64{"fetcher/content/" + tt.wantReason: 1}, d.points(t))
				require.Contains(t, logged.String(), "reason="+tt.wantReason)
				if tt.wantReason == telemetry.ReasonScanner || tt.wantReason == ocmaccess.ReasonDigest {
					require.Empty(t, registry.Requests(), "no registry is asked, and no token is made, for content that is handed over")
				}
			} else {
				require.Equal(t, scan.TargetKindReference, target.Kind)
				require.Len(t, target.Parts, 1)
				reference := target.Parts[0].Reference
				require.NotNil(t, reference)
				require.Nil(t, target.Parts[0].Content)
				require.Equal(t, registry.Host()+"/team/app@"+artifact, reference.OCI, "the scanner fetches by the digest of the artifact of the task")
				require.Zero(t, source.downloads, "nothing is downloaded when the scanner fetches")
				require.Equal(t, map[string]string{DetailFetch: telemetry.FetchReference}, details)
				require.Equal(t, map[string]int64{"fetcher/reference/" + telemetry.ReasonEligible: 1}, d.points(t))
				if tt.wantToken {
					require.NotNil(t, reference.Credential)
					require.Equal(t, []string{reference.Credential.BearerToken}, registry.Tokens(), "the one credential is a token of the registry")
					require.NotContains(t, logged.String(), reference.Credential.BearerToken)
					require.NotContains(t, string(fetchDetails(r)), reference.Credential.BearerToken)
					requireNoLogin(t, reference.Credential.BearerToken)
				} else {
					require.Nil(t, reference.Credential)
				}
				requireNoLogin(t, fmt.Sprintf("%+v %#v", target, reference))
			}
			requireNoLogin(t, string(fetchDetails(r)))
			requireNoLogin(t, logged.String())
			require.Equal(t, fetchDetails(r), d.record(r, store.ScanFailed, "the scanner failed").Details, "a scan that fails says how its content got to the scanner as well")
		})
	}
}

// TestRetryAsksForAFreshToken: every attempt of a task makes its request anew, and with
// it the reference: a scanner whose fetch failed because the token had run out is
// handed another token with the next attempt, never the one it had.
func TestRetryAsksForAFreshToken(t *testing.T) {
	registry := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, serviceUser, serviceSecret))
	manifest := servedImage(t, registry)
	client, repository := accessTo(t, registry, true)
	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: "1.0.0"}},
		Type:        "ociImage", Relation: descriptor.ExternalRelation,
		Digest: &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: strings.TrimPrefix(manifest, "sha256:")},
		Access: &ociaccessv1.OCIImage{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), ImageReference: registry.Host() + "/team/app@" + manifest},
	}
	desc := &descriptor.Descriptor{Component: descriptor.Component{
		ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "example.org/app", Version: "1.0.0"}},
		Resources:     []descriptor.Resource{*res},
	}}

	// What the scanner answers when its fetch failed sends the task back for another
	// attempt, which counts.
	failed := fmt.Errorf("send scan request: %w", &service.Error{Status: http.StatusBadGateway, Code: service.CodeFetchFailed, Message: "the credential has expired"})
	require.Equal(t, retry, classify(failed))
	require.Equal(t, retry, classify(fmt.Errorf("%w: fetch %s", scan.ErrFetch, res.Name)))

	var tokens []string
	for attempt := 1; attempt <= 2; attempt++ {
		r := &run{
			task: &store.Task{ID: 7, Kind: store.TaskContent, Scanner: "fetcher", Digest: manifest, Attempts: attempt}, ctx: t.Context(),
			capabilities: scan.Capabilities{Name: "fetcher", TargetKinds: fetchingKinds},
		}
		spooled := &spool{source: &counting{}, root: t.TempDir()}
		target, err := scan.Prepare(t.Context(), &referring{spool: spooled, run: r, ocm: client, desc: desc, repository: repository}, res, scan.ModeBinary)
		require.NoError(t, err)
		require.Equal(t, scan.TargetKindReference, target.Kind)
		credential := target.Parts[0].Reference.Credential
		require.NotNil(t, credential)
		require.False(t, credential.Expired(time.Now()))
		tokens = append(tokens, credential.BearerToken)
	}
	require.NotEqual(t, tokens[0], tokens[1], "the second attempt is handed another token")
	require.Equal(t, tokens, registry.Tokens(), "one token per attempt, each asked of the registry for that attempt")
}

func TestFetchedDetails(t *testing.T) {
	require.Equal(t, map[string]string{"fetch": "reference"}, (&fetched{reference: true, reason: telemetry.ReasonEligible}).details())
	require.Equal(t, map[string]string{"fetch": "content", "fetch_fallback": "static_credentials: the registry has no token service"},
		(&fetched{reason: ocmaccess.ReasonStaticLogin, detail: "the registry has no token service"}).details())
	require.Nil(t, fetchDetails(&run{}), "the scan of a scanner that is not configured to fetch says nothing about fetching")
}

// TestFetchKept: what a task keeps while it waits for a scanner that accepted its scan
// for later (202) is what the details of the scan say when the report is read: how the
// content got to the scanner, with the reason that was decided at the request.
func TestFetchKept(t *testing.T) {
	tests := []struct {
		name    string
		decided *fetched
		want    map[string]string
	}{
		{name: "the scanner fetched", decided: &fetched{reference: true, reason: telemetry.ReasonEligible}, want: map[string]string{"fetch": "reference"}},
		{
			name:    "the scanner was handed the content, for the reason of the request",
			decided: &fetched{reason: ocmaccess.ReasonStaticLogin, detail: "the registry has no token service"},
			want:    map[string]string{"fetch": "content", "fetch_fallback": "static_credentials: the registry has no token service"},
		},
		{
			name:    "what was found is kept as it was written, colons included",
			decided: &fetched{reason: reasonError, detail: "probing registry.example.org:5000: dial tcp: lookup failed"},
			want:    map[string]string{"fetch": "content", "fetch_fallback": "error: probing registry.example.org:5000: dial tcp: lookup failed"},
		},
		{name: "a request that decided nothing keeps nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// What park stores with the task, and what the run that polls reads from it.
			kept := fetchDetails(&run{fetch: tt.decided})
			r := &run{fetch: fetchKept(kept)}
			if tt.want == nil {
				require.Nil(t, kept)
				require.Nil(t, r.fetch)
				require.Nil(t, fetchDetails(r))
				return
			}
			require.Equal(t, tt.decided, r.fetch)
			details := map[string]string{}
			require.NoError(t, json.Unmarshal(fetchDetails(r), &details))
			require.Equal(t, tt.want, details)
		})
	}
	// Details that say nothing about fetching, or are no object, decide nothing.
	for _, kept := range []string{`{}`, `{"other":"member"}`, `{"fetch":"somehow"}`, `[]`, `null`} {
		require.Nil(t, fetchKept([]byte(kept)), kept)
	}
}
