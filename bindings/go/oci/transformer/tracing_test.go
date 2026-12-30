package transformer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	blobv1alpha1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ctfspec "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	tracingComponent = "ocm.software/tracing"
	tracingVersion   = "1.0.0"
)

// recordSpans installs a recording global tracer provider for the test and
// returns the recorder and a context holding a parent span context, which
// stands in for the Transformation.Process span of the graph runtime.
func recordSpans(t *testing.T) (*tracetest.SpanRecorder, context.Context, trace.SpanContext) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
	})
	return rec, trace.ContextWithSpanContext(t.Context(), parent), parent
}

// spansByName returns the ended spans with the given name.
func spansByName(rec *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// requireChildSpan returns the one ended span called name and checks that it
// is a direct child of parent.
func requireChildSpan(t *testing.T, rec *tracetest.SpanRecorder, name string, parent trace.SpanContext) sdktrace.ReadOnlySpan {
	t.Helper()
	spans := spansByName(rec, name)
	require.Len(t, spans, 1, "span %s", name)
	require.Equal(t, parent.SpanID(), spans[0].Parent().SpanID(), "parent of span %s", name)
	require.Equal(t, parent.TraceID(), spans[0].SpanContext().TraceID(), "trace of span %s", name)
	return spans[0]
}

func requireAttr(t *testing.T, s sdktrace.ReadOnlySpan, key, want string) {
	t.Helper()
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			require.Equal(t, want, kv.Value.String(), "attribute %s of span %s", key, s.Name())
			return
		}
	}
	require.Failf(t, "missing attribute", "span %s has no attribute %s", s.Name(), key)
}

func tracingScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	scheme.MustRegisterScheme(v1alpha1.Scheme)
	v2.MustAddToScheme(scheme)
	return scheme
}

func tracingCTF(t *testing.T) ctfspec.Repository {
	t.Helper()
	return ctfspec.Repository{
		Type:       runtime.NewVersionedType(ctfspec.Type, ctfspec.Version),
		FilePath:   t.TempDir(),
		AccessMode: ctfspec.AccessModeReadWrite + "|" + ctfspec.AccessModeCreate,
	}
}

func tracingDescriptor() *descriptor.Descriptor {
	return &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: tracingComponent, Version: tracingVersion}},
			Provider:      descriptor.Provider{Name: "test-provider"},
		},
	}
}

// failingResolver fails every credential lookup with an error other than
// credentials.ErrNotFound.
type failingResolver struct{}

func (failingResolver) Resolve(context.Context, runtime.Identity) (runtime.Typed, error) {
	return nil, errors.New("credential store unavailable")
}

// identifiedProvider gives every repository a credential consumer identity,
// which a CTF provider does not, so that a resolver gets called.
type identifiedProvider struct {
	repository.ComponentVersionRepositoryProvider
}

func (identifiedProvider) GetComponentVersionRepositoryCredentialConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return runtime.Identity{"type": "test"}, nil
}

func TestTracing_AddAndGetComponentVersion(t *testing.T) {
	repoSpec := tracingCTF(t)
	repos := provider.NewComponentVersionRepositoryProvider()
	scheme := tracingScheme()

	v2desc, err := descriptor.ConvertToV2(scheme, tracingDescriptor())
	require.NoError(t, err)

	rec, ctx, parent := recordSpans(t)
	_, err = (&AddComponentVersion{Scheme: scheme, RepoProvider: repos}).Transform(ctx, &v1alpha1.CTFAddComponentVersion{
		Type: runtime.NewVersionedType(v1alpha1.CTFAddComponentVersionType, v1alpha1.Version),
		Spec: &v1alpha1.CTFAddComponentVersionSpec{Repository: repoSpec, Descriptor: v2desc},
	})
	require.NoError(t, err)

	pc := parent
	repoSpan := requireChildSpan(t, rec, SpanGetRepository, pc)
	requireAttr(t, repoSpan, AttrRepositoryType, repoSpec.GetType().String())
	add := requireChildSpan(t, rec, SpanAddComponentVersion, pc)
	requireAttr(t, add, oci.AttrComponentName, tracingComponent)
	requireAttr(t, add, oci.AttrComponentVersion, tracingVersion)
	require.Equal(t, codes.Unset, add.Status().Code)

	// A new recorder, since both transformers open a repository.
	rec, ctx, pc = recordSpans(t)
	_, err = (&GetComponentVersion{Scheme: scheme, RepoProvider: repos}).Transform(ctx, &v1alpha1.CTFGetComponentVersion{
		Type: runtime.NewVersionedType(v1alpha1.CTFGetComponentVersionType, v1alpha1.Version),
		Spec: &v1alpha1.CTFGetComponentVersionSpec{Repository: repoSpec, Component: tracingComponent, Version: tracingVersion},
	})
	require.NoError(t, err)

	requireChildSpan(t, rec, SpanGetRepository, pc)
	get := requireChildSpan(t, rec, SpanGetComponentVersion, pc)
	requireAttr(t, get, oci.AttrComponentName, tracingComponent)
	// The span of the OCI repository nests under the step span.
	requireChildSpan(t, rec, oci.SpanGetComponentVersion, get.SpanContext())
}

func TestTracing_GetComponentVersion_FailedStepSetsError(t *testing.T) {
	scheme := tracingScheme()
	repos := provider.NewComponentVersionRepositoryProvider()
	spec := &v1alpha1.CTFGetComponentVersion{
		Type: runtime.NewVersionedType(v1alpha1.CTFGetComponentVersionType, v1alpha1.Version),
		Spec: &v1alpha1.CTFGetComponentVersionSpec{Repository: tracingCTF(t), Component: tracingComponent, Version: tracingVersion},
	}

	t.Run("missing component version", func(t *testing.T) {
		rec, ctx, parent := recordSpans(t)
		_, err := (&GetComponentVersion{Scheme: scheme, RepoProvider: repos}).Transform(ctx, spec)
		require.Error(t, err)
		get := requireChildSpan(t, rec, SpanGetComponentVersion, parent)
		require.Equal(t, codes.Error, get.Status().Code)
		require.Equal(t, codes.Unset, requireChildSpan(t, rec, SpanGetRepository, parent).Status().Code)
	})

	t.Run("failing credential resolver", func(t *testing.T) {
		rec, ctx, _ := recordSpans(t)
		_, err := (&GetComponentVersion{Scheme: scheme, RepoProvider: identifiedProvider{repos}, CredentialProvider: failingResolver{}}).Transform(ctx, spec)
		require.ErrorContains(t, err, "failed resolving credentials")
		require.Empty(t, spansByName(rec, SpanGetRepository))
	})
}

func TestTracing_GetLocalResource(t *testing.T) {
	ctx := t.Context()
	repoSpec := tracingCTF(t)
	repos := provider.NewComponentVersionRepositoryProvider()
	scheme := tracingScheme()

	repo, err := repos.GetComponentVersionRepository(ctx, &repoSpec, nil)
	require.NoError(t, err)
	added, err := repo.AddLocalResource(ctx, tracingComponent, tracingVersion, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "blob", Version: tracingVersion}},
		Type:        "plainText",
		Relation:    descriptor.LocalRelation,
		Access: &v2.LocalBlob{
			Type:      runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
			MediaType: "text/plain",
		},
	}, inmemory.New(bytes.NewReader([]byte("content")), inmemory.WithMediaType("text/plain")))
	require.NoError(t, err)
	desc := tracingDescriptor()
	desc.Component.Resources = []descriptor.Resource{*added}
	require.NoError(t, repo.AddComponentVersion(ctx, desc))

	transformer := &GetLocalResource{Scheme: scheme, RepoProvider: repos, TempDir: t.TempDir()}
	spec := func(name string) *v1alpha1.CTFGetLocalResource {
		return &v1alpha1.CTFGetLocalResource{
			Type: runtime.NewVersionedType(v1alpha1.CTFGetLocalResourceType, v1alpha1.Version),
			Spec: &v1alpha1.CTFGetLocalResourceSpec{
				Repository:       repoSpec,
				Component:        tracingComponent,
				Version:          tracingVersion,
				ResourceIdentity: runtime.Identity{descriptor.IdentityAttributeName: name},
			},
		}
	}

	t.Run("success", func(t *testing.T) {
		rec, ctx, parent := recordSpans(t)
		_, err := transformer.Transform(ctx, spec("blob"))
		require.NoError(t, err)

		pc := parent
		requireChildSpan(t, rec, SpanGetRepository, pc)
		get := requireChildSpan(t, rec, SpanGetLocalResource, pc)
		requireAttr(t, get, AttrResourceName, "blob")
		requireAttr(t, get, oci.AttrComponentVersion, tracingVersion)
		requireChildSpan(t, rec, oci.SpanGetLocalResource, get.SpanContext())
		buffer := requireChildSpan(t, rec, SpanBufferBlob, pc)
		require.Equal(t, codes.Unset, buffer.Status().Code)
	})

	t.Run("missing resource", func(t *testing.T) {
		rec, ctx, parent := recordSpans(t)
		_, err := transformer.Transform(ctx, spec("missing"))
		require.Error(t, err)
		get := requireChildSpan(t, rec, SpanGetLocalResource, parent)
		require.Equal(t, codes.Error, get.Status().Code)
		require.NotEmpty(t, get.Events(), "error event recorded")
		require.Empty(t, spansByName(rec, SpanBufferBlob))
	})
}

func TestTracing_AddLocalResource(t *testing.T) {
	scheme := tracingScheme()
	file := filepath.Join(t.TempDir(), "blob.txt")
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o600))

	rec, ctx, parent := recordSpans(t)
	transformer := &AddLocalResource{Scheme: scheme, RepoProvider: provider.NewComponentVersionRepositoryProvider()}
	_, err := transformer.Transform(ctx, &v1alpha1.CTFAddLocalResource{
		Type: runtime.NewVersionedType(v1alpha1.CTFAddLocalResourceType, v1alpha1.Version),
		Spec: &v1alpha1.CTFAddLocalResourceSpec{
			Repository: tracingCTF(t),
			Component:  tracingComponent,
			Version:    tracingVersion,
			Resource: &v2.Resource{
				ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "blob", Version: tracingVersion}},
				Type:        "plainText",
				Relation:    v2.LocalRelation,
				Access: &runtime.Raw{
					Type: runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
					Data: []byte(`{"type":"localBlob/v1","mediaType":"text/plain"}`),
				},
			},
			File: blobv1alpha1.File{
				Type:      runtime.NewVersionedType(blobv1alpha1.FileType, blobv1alpha1.Version),
				URI:       fileURI(t, file),
				MediaType: "text/plain",
			},
		},
	})
	require.NoError(t, err)

	// The upload span is started by the OCI repository, directly under the
	// transformation, with no transformer span around it.
	add := requireChildSpan(t, rec, oci.SpanAddLocalResource, parent)
	require.Equal(t, oci.ScopeName, add.InstrumentationScope().Name)
	requireAttr(t, add, oci.AttrComponentName, tracingComponent)
	requireAttr(t, add, oci.AttrComponentVersion, tracingVersion)
	requireAttr(t, add, AttrResourceName, "blob")
	requireAttr(t, add, AttrResourceVersion, tracingVersion)
	require.Empty(t, spansByName(rec, "Transformer.AddLocalResource"))
}

func TestTracing_TransferLocalBlob(t *testing.T) {
	ctx := t.Context()
	sourceSpec, targetSpec := tracingCTF(t), tracingCTF(t)
	repos := provider.NewComponentVersionRepositoryProvider()

	source, err := repos.GetComponentVersionRepository(ctx, &sourceSpec, nil)
	require.NoError(t, err)
	added, err := source.AddLocalResource(ctx, tracingComponent, tracingVersion, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "blob", Version: tracingVersion}},
		Type:        "plainText",
		Relation:    descriptor.LocalRelation,
		Access: &v2.LocalBlob{
			Type:      runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
			MediaType: "text/plain",
		},
	}, inmemory.New(bytes.NewReader([]byte("content")), inmemory.WithMediaType("text/plain")))
	require.NoError(t, err)
	desc := tracingDescriptor()
	desc.Component.Resources = []descriptor.Resource{*added}
	require.NoError(t, source.AddComponentVersion(ctx, desc))

	rec, ctx, parent := recordSpans(t)
	_, err = (&TransferLocalBlob{Scheme: tracingScheme(), RepoProvider: repos}).Transform(ctx, &v1alpha1.TransferCTFLocalBlobToCTFLocalBlob{
		Type: v1alpha1.TransferCTFLocalBlobToCTFLocalBlobV1alpha1,
		Spec: &v1alpha1.TransferCTFLocalBlobToCTFLocalBlobSpec{
			Source: v1alpha1.CTFLocalBlobSource{
				Repository:       sourceSpec,
				Component:        tracingComponent,
				Version:          tracingVersion,
				ResourceIdentity: runtime.Identity{descriptor.IdentityAttributeName: "blob"},
			},
			Repository: targetSpec,
		},
	})
	require.NoError(t, err)

	// The upload span is started by the target OCI repository, directly under
	// the transformation, with no transformer span around it.
	add := requireChildSpan(t, rec, oci.SpanAddLocalResource, parent)
	require.Equal(t, oci.ScopeName, add.InstrumentationScope().Name)
	requireAttr(t, add, oci.AttrComponentName, tracingComponent)
	requireAttr(t, add, oci.AttrComponentVersion, tracingVersion)
	requireAttr(t, add, AttrResourceName, "blob")
	require.Empty(t, spansByName(rec, "Transformer.AddLocalResource"))
}
