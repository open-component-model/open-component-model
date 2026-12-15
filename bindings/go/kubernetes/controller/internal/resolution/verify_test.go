package resolution

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/signinghandler"
	"ocm.software/open-component-model/bindings/go/repository"
	rsahandler "ocm.software/open-component-model/bindings/go/rsa/signing/handler"
	rsasigningv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
)

type fakeRepository struct {
	repository.ComponentVersionRepository
	desc *descriptor.Descriptor
	err  error
}

func (f *fakeRepository) GetComponentVersion(context.Context, string, string) (*descriptor.Descriptor, error) {
	return f.desc, f.err
}

func TestGetComponentVersion(t *testing.T) {
	desc := &descriptor.Descriptor{
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/test", Version: "1.0.0"},
			},
			Provider: descriptor.Provider{Name: "ocm.software"},
		},
	}

	digest, err := signing.GenerateDigest(t.Context(), desc, slog.New(slog.DiscardHandler),
		signing.LegacyNormalisationAlgo, crypto.SHA256.String())
	require.NoError(t, err)

	matching := &v2.Digest{
		HashAlgorithm:          digest.HashAlgorithm,
		NormalisationAlgorithm: digest.NormalisationAlgorithm,
		Value:                  digest.Value,
	}
	mismatching := &v2.Digest{
		HashAlgorithm:          digest.HashAlgorithm,
		NormalisationAlgorithm: digest.NormalisationAlgorithm,
		Value:                  "deadbeef",
	}
	repoErr := errors.New("registry unavailable")

	withReference := func(d descriptor.Digest) *descriptor.Descriptor {
		c := *desc
		c.Component.References = []descriptor.Reference{{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "child", Version: "1.0.0"}},
			Component:   "ocm.software/child",
			Digest:      d,
		}}
		return &c
	}
	weakReference := withReference(descriptor.Digest{
		HashAlgorithm: "MD5", NormalisationAlgorithm: "jsonNormalisation/v4alpha1", Value: "abcd",
	})

	tests := []struct {
		name string
		repo *fakeRepository
		opts resolveOptions
		// fipsEnforced simulates GODEBUG=fips140=only.
		fipsEnforced bool
		wantErr      string
	}{
		{
			name: "no verification returns the descriptor",
			repo: &fakeRepository{desc: desc},
		},
		{
			name:    "repository error is returned",
			repo:    &fakeRepository{err: repoErr},
			wantErr: repoErr.Error(),
		},
		{
			name: "matching digest",
			repo: &fakeRepository{desc: desc},
			opts: resolveOptions{digest: matching},
		},
		{
			name:    "mismatching digest",
			repo:    &fakeRepository{desc: desc},
			opts:    resolveOptions{digest: mismatching},
			wantErr: "digest mismatch",
		},
		{
			name: "digest and verifications are mutually exclusive",
			repo: &fakeRepository{desc: desc},
			opts: resolveOptions{
				digest:        matching,
				verifications: []verification.Verification{{Signature: "sig"}},
			},
			wantErr: "mutually exclusive",
		},
		{
			name:    "verifications require a signing registry",
			repo:    &fakeRepository{desc: desc},
			opts:    resolveOptions{verifications: []verification.Verification{{Signature: "sig"}}},
			wantErr: "signing registry is required",
		},
		{
			// Without a signing registry the verification fails, so reaching that error proves that the
			// digestibility check no longer returns first. The component envtest specs pin that the
			// signatures themselves are verified.
			name:    "verifications run for a descriptor that is not safely digestible",
			repo:    &fakeRepository{desc: withReference(descriptor.Digest{})},
			opts:    resolveOptions{verifications: []verification.Verification{{Signature: "sig"}}},
			wantErr: "signing registry is required",
		},
		{
			name:         "weak reference digest is refused with fips140=only",
			repo:         &fakeRepository{desc: weakReference},
			opts:         resolveOptions{verifications: []verification.Verification{{Signature: "sig"}}},
			fipsEnforced: true,
			wantErr:      "refusing to verify",
		},
		{
			// Reaching the signing registry error proves that verification continues after the weak hash.
			name:    "weak reference digest is only logged without fips140=only",
			repo:    &fakeRepository{desc: weakReference},
			opts:    resolveOptions{verifications: []verification.Verification{{Signature: "sig"}}},
			wantErr: "signing registry is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			original := digestHashAlgorithmsEnforced
			digestHashAlgorithmsEnforced = func() bool { return tt.fipsEnforced }
			t.Cleanup(func() { digestHashAlgorithmsEnforced = original })

			tt.opts.component = desc.Component.Name
			tt.opts.version = desc.Component.Version
			tt.opts.repository = tt.repo

			got, err := getComponentVersion(t.Context(), tt.opts)
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				r.Nil(got)

				return
			}

			r.NoError(err)
			r.Equal(desc, got)
		})
	}
}

// A descriptor that is not safely digestible but carries a valid signature is returned together with
// ErrNotSafelyDigestible, so callers can report a warning instead of failing.
func TestGetComponentVersion_VerifiedButNotSafelyDigestible(t *testing.T) {
	r := require.New(t)

	desc := &descriptor.Descriptor{
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/test", Version: "1.0.0"},
			},
			Provider: descriptor.Provider{Name: "ocm.software"},
			References: []descriptor.Reference{{
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "child", Version: "1.0.0"}},
				Component:   "ocm.software/child",
			}},
		},
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	r.NoError(err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	r.NoError(err)
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	priv := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	scheme := runtime.NewScheme()
	r.NoError(scheme.RegisterScheme(rsasigningv1alpha1.Scheme))
	handler, err := rsahandler.New(scheme, false)
	r.NoError(err)
	registry := signinghandler.NewSigningRegistry(t.Context())
	r.NoError(registry.RegisterInternalComponentSignatureHandler(handler))

	dig, err := signing.GenerateDigest(t.Context(), desc, slog.New(slog.DiscardHandler),
		signing.DefaultNormalisationAlgorithm, crypto.SHA256.String())
	r.NoError(err)
	info, err := handler.Sign(t.Context(), *dig, &rsasigningv1alpha1.Config{
		SignatureAlgorithm:      rsasigningv1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: rsasigningv1alpha1.SignatureEncodingPolicyPlain,
	}, &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEM: pub, PrivateKeyPEM: priv})
	r.NoError(err)
	sig := descriptor.Signature{Name: "sig", Digest: *dig, Signature: info}
	desc.Signatures = append(desc.Signatures, sig)

	id, err := handler.GetVerifyingCredentialConsumerIdentity(t.Context(), sig, nil)
	r.NoError(err)
	graph := credentials.NewStaticTypedCredentialsResolver(map[string]runtime.Typed{
		id.String(): &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEM: pub},
	})

	verifier := &rsasigningv1alpha1.Config{}
	_, err = rsasigningv1alpha1.Scheme.DefaultType(verifier)
	r.NoError(err)

	got, err := getComponentVersion(t.Context(), resolveOptions{
		component: "ocm.software/test", version: "1.0.0",
		repository: &fakeRepository{desc: desc}, credentialGraph: graph, signingRegistry: registry,
		verifications: []verification.Verification{{Signature: "sig", Verifier: verifier}},
	})
	r.ErrorIs(err, ErrNotSafelyDigestible)
	r.ErrorContains(err, "missing digest in componentReference for child:1.0.0")
	r.Same(desc, got)
}
