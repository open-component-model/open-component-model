package scan_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestFromDescriptor(t *testing.T) {
	r := require.New(t)

	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta:    descriptor.ObjectMeta{Name: "image", Version: "1.2.3"},
			ExtraIdentity: runtime.Identity{"architecture": "arm64", "os": "linux", "name": "image"},
		},
		Type:   "ociImage",
		Digest: &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: hex64},
	}

	got := scan.FromDescriptor("example.org/app", "1.0.0", res)
	r.Equal(scan.Resource{
		ComponentName:    "example.org/app",
		ComponentVersion: "1.0.0",
		Name:             "image",
		Version:          "1.2.3",
		Type:             "ociImage",
		ExtraIdentity:    map[string]string{"architecture": "arm64", "os": "linux"},
		Digest:           "sha256:" + hex64,
		Kind:             scan.KindResource,
	}, got)

	got.ExtraIdentity["os"] = "windows"
	r.Equal("linux", res.ExtraIdentity["os"], "the descriptor must not be changed through the result")
	r.Contains(res.ExtraIdentity, "name")

	t.Run("without extra identity and digest", func(t *testing.T) {
		r := require.New(t)
		got := scan.FromDescriptor("c", "1", &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta:    descriptor.ObjectMeta{Name: "blob"},
				ExtraIdentity: runtime.Identity{"name": "blob"},
			},
			Type: "blob",
		})
		r.Equal(scan.Resource{ComponentName: "c", ComponentVersion: "1", Name: "blob", Type: "blob", Kind: scan.KindResource}, got)
	})

	t.Run("nil resource", func(t *testing.T) {
		require.Equal(t, scan.Resource{ComponentName: "c", ComponentVersion: "1"}, scan.FromDescriptor("c", "1", nil))
	})
}

func TestDigestString(t *testing.T) {
	tests := []struct {
		name   string
		digest *descriptor.Digest
		want   string
	}{
		{name: "nil", digest: nil, want: ""},
		{name: "SHA-256", digest: &descriptor.Digest{HashAlgorithm: "SHA-256", Value: hex64}, want: "sha256:" + hex64},
		{name: "SHA-512", digest: &descriptor.Digest{HashAlgorithm: "SHA-512", Value: hex64 + hex64}, want: "sha512:" + hex64 + hex64},
		{name: "spelling of older descriptors", digest: &descriptor.Digest{HashAlgorithm: "sha256", Value: hex64}, want: "sha256:" + hex64},
		{name: "other algorithm", digest: &descriptor.Digest{HashAlgorithm: "SHA-384", Value: hex64}, want: ""},
		{name: "no algorithm", digest: &descriptor.Digest{Value: hex64}, want: ""},
		{name: "no value", digest: &descriptor.Digest{HashAlgorithm: "SHA-256"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, scan.DigestString(tt.digest))
		})
	}
}

func TestNormaliseExtraIdentity(t *testing.T) {
	tests := []struct {
		name        string
		id          map[string]string
		omitVersion bool
		want        string
	}{
		{name: "nil", id: nil, want: ""},
		{name: "empty", id: map[string]string{}, want: ""},
		{name: "one attribute", id: map[string]string{"os": "linux"}, want: "os:linux"},
		{
			name: "keys are sorted",
			id:   map[string]string{"version": "1.0", "os": "linux", "architecture": "amd64"},
			want: "architecture:amd64_os:linux_version:1.0",
		},
		{
			name:        "version omitted",
			id:          map[string]string{"version": "1.0", "os": "linux", "architecture": "amd64"},
			omitVersion: true,
			want:        "architecture:amd64_os:linux",
		},
		{name: "only the version, omitted", id: map[string]string{"version": "1.0"}, omitVersion: true, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, scan.NormaliseExtraIdentity(tt.id, tt.omitVersion))
		})
	}
}

func TestResource_LineageKey(t *testing.T) {
	r := require.New(t)

	res := scan.Resource{
		ComponentName:    "example.org/app",
		ComponentVersion: "1.0.0",
		Name:             "image",
		Version:          "1.2.3",
		Type:             "ociImage",
		ExtraIdentity:    map[string]string{"os": "linux", "version": "1.2.3"},
		Digest:           "sha256:" + hex64,
	}
	r.Equal("example.org/app|image|ociImage|os:linux", res.LineageKey())

	next := res
	next.ComponentVersion = "2.0.0"
	next.Version = "2.0.0"
	next.ExtraIdentity = map[string]string{"os": "linux", "version": "2.0.0"}
	next.Digest = ""
	r.Equal(res.LineageKey(), next.LineageKey(), "versions and content do not change the lineage")

	r.Equal("c|n|t|", scan.Resource{ComponentName: "c", Name: "n", Type: "t"}.LineageKey())

	// A resource has the same lineage whether its kind is spelled out or not; a source
	// and a runtime artefact of the same name have lineages of their own.
	artefact := scan.Resource{ComponentName: "c", Name: "n", Type: "t", ExtraIdentity: map[string]string{"os": "linux"}}
	for kind, want := range map[string]string{
		"":                "c|n|t|os:linux",
		scan.KindResource: "c|n|t|os:linux",
		scan.KindSource:   "source|c|n|t|os:linux",
		scan.KindRuntime:  "runtime|c|n|t|os:linux",
	} {
		artefact.Kind = kind
		r.Equal(want, artefact.LineageKey(), "kind %q", kind)
	}
}

func TestResource_Kind(t *testing.T) {
	r := require.New(t)
	r.Equal(scan.KindResource, scan.Resource{}.EffectiveKind(), "a kind that is not set means a resource")
	r.Equal(scan.KindSource, scan.Resource{Kind: scan.KindSource}.EffectiveKind())
	for _, kind := range []string{"", scan.KindResource, scan.KindSource, scan.KindRuntime} {
		r.True(scan.ValidKind(kind), kind)
	}
	r.False(scan.ValidKind("artefact"))
	r.False(scan.ValidKind("Resource"))
}
