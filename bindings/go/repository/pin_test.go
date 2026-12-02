package repository

import (
	"bytes"
	"crypto"
	"log/slog"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/algorithms"
	jsonv1 "ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v1"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha2"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
)

func TestParseDigestPin(t *testing.T) {
	hex256 := strings.Repeat("ab", 32)
	tests := []struct {
		pin     string
		want    *descruntime.Digest
		wantErr string
	}{
		{
			pin:  "sha256:" + hex256,
			want: &descruntime.Digest{HashAlgorithm: "SHA-256", Value: hex256},
		},
		{
			pin:  "jsonNormalisation.v4alpha1+sha512:" + strings.Repeat("cd", 64),
			want: &descruntime.Digest{HashAlgorithm: "SHA-512", NormalisationAlgorithm: "jsonNormalisation/v4alpha1", Value: strings.Repeat("cd", 64)},
		},
		{
			pin:  "SHA256:" + strings.ToUpper(hex256),
			want: &descruntime.Digest{HashAlgorithm: "SHA-256", Value: hex256},
		},
		{pin: "md5:" + strings.Repeat("ab", 16), wantErr: "unsupported hash"},
		{pin: "sha256:" + hex256[2:], wantErr: "must have 64 hex characters"},
		{pin: "+sha256:" + hex256, wantErr: "invalid digest pin"},
	}
	for _, tt := range tests {
		t.Run(tt.pin, func(t *testing.T) {
			got, err := ParseDigestPin(tt.pin)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, strings.ToLower(tt.pin), strings.ToLower(FormatDigestPin(got)), "formatting round-trips")
		})
	}
}

func TestVerifyNormalizedPin_LegacyV3(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	desc := &descruntime.Descriptor{
		Component: descruntime.Component{
			ComponentMeta: descruntime.ComponentMeta{
				ObjectMeta: descruntime.ObjectMeta{Name: "acme.org/test", Version: "1.0.0"},
			},
			Provider: descruntime.Provider{Name: "acme"},
		},
	}

	generated, err := signing.GenerateDigest(ctx, desc, slog.Default(), v4alpha1.Algorithm, crypto.SHA256.String())
	r.NoError(err)

	v3Pin, err := ParseDigestPin("jsonNormalisation.v3+sha256:" + generated.Value)
	r.NoError(err)
	r.NoError(verifyNormalizedPin(ctx, desc, v3Pin), "a legacy v3 pin verifies like a v4alpha1 pin")

	wrong, err := ParseDigestPin("jsonNormalisation.v3+sha256:" + strings.Repeat("00", 32))
	r.NoError(err)
	r.ErrorContains(verifyNormalizedPin(ctx, desc, wrong), "does not match pinned digest")
}

// TestVerifyNormalizedPin_LegacyV3NullLabel: a jsonNormalisation/v3 pin taken
// from an OCM v1 signature over a signed label with value: null verifies, as
// it does for signature verification. OCM v1 keeps "value":null in the
// normalised bytes, while v4alpha2 drops it.
func TestVerifyNormalizedPin_LegacyV3NullLabel(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	desc := &descruntime.Descriptor{
		Component: descruntime.Component{
			ComponentMeta: descruntime.ComponentMeta{
				ObjectMeta: descruntime.ObjectMeta{
					Name:    "acme.org/test",
					Version: "1.0.0",
					Labels:  []descruntime.Label{{Name: "foo", Value: []byte(`null`), Signing: true}},
				},
			},
			Provider: descruntime.Provider{Name: "acme"},
		},
	}

	legacy, err := v4alpha2.NormaliseLegacyV3(desc)
	r.NoError(err)
	r.Contains(string(legacy), `"value":null`)
	v3Pin, err := ParseDigestPin("jsonNormalisation.v3+sha256:" + digest.SHA256.FromBytes(legacy).Encoded())
	r.NoError(err)
	r.NoError(verifyNormalizedPin(ctx, desc, v3Pin), "a v3 pin over the v1 bytes with a null label value must verify")

	recorded, err := signing.GenerateDigest(ctx, desc, slog.Default(), v4alpha2.Algorithm, crypto.SHA256.String())
	r.NoError(err)
	v4Pin, err := ParseDigestPin(FormatDigestPin(recorded))
	r.NoError(err)
	r.NoError(verifyNormalizedPin(ctx, desc, v4Pin), "a pin recorded as v4alpha2 must keep verifying")

	// A v3 pin over the v4alpha2 bytes: the error names the digest of the v1 bytes it was
	// checked against, not a v4alpha2 digest equal to the pin.
	v3OverV4, err := ParseDigestPin("jsonNormalisation.v3+sha256:" + recorded.Value)
	r.NoError(err)
	err = verifyNormalizedPin(ctx, desc, v3OverV4)
	r.ErrorIs(err, algorithms.ErrDigestMismatch)
	r.ErrorContains(err, "does not match pinned digest")
	r.ErrorContains(err, digest.SHA256.FromBytes(legacy).Encoded())
	r.NotContains(err.Error(), "resolved digest is")

	wrong, err := ParseDigestPin("jsonNormalisation.v4alpha2+sha256:" + strings.Repeat("00", 32))
	r.NoError(err)
	err = verifyNormalizedPin(ctx, desc, wrong)
	r.ErrorIs(err, algorithms.ErrDigestMismatch)
	r.ErrorContains(err, "resolved digest is "+FormatDigestPin(recorded))
}

// TestVerifyNormalizedPin_V1 is a regression for the verify-only guard: a
// jsonNormalisation/v1 normalized pin must verify. Read-only verification goes
// through GenerateDigest, which used to carry the signing block and wrongly
// rejected this path with "supported for verification only, not signing".
func TestVerifyNormalizedPin_V1(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	desc := &descruntime.Descriptor{
		Component: descruntime.Component{
			ComponentMeta: descruntime.ComponentMeta{
				ObjectMeta: descruntime.ObjectMeta{Name: "acme.org/test", Version: "1.0.0"},
			},
			Provider: descruntime.Provider{Name: "acme"},
		},
	}

	generated, err := signing.GenerateDigest(ctx, desc, slog.Default(), jsonv1.Algorithm, crypto.SHA256.String())
	r.NoError(err)

	v1Pin, err := ParseDigestPin("jsonNormalisation.v1+sha256:" + generated.Value)
	r.NoError(err)
	r.NoError(verifyNormalizedPin(ctx, desc, v1Pin), "a v1 pin must verify (v1 is verify-only, not sign-only)")

	wrong, err := ParseDigestPin("jsonNormalisation.v1+sha256:" + strings.Repeat("00", 32))
	r.NoError(err)
	r.ErrorContains(verifyNormalizedPin(ctx, desc, wrong), "does not match pinned digest")
}

// A normalized pin under an older normalisation must warn on a match, so users
// upgrade it; a pin under the default must not.
func TestVerifyNormalizedPin_WarnsNonDefault(t *testing.T) {
	r := require.New(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	desc := &descruntime.Descriptor{
		Component: descruntime.Component{
			ComponentMeta: descruntime.ComponentMeta{
				ObjectMeta: descruntime.ObjectMeta{Name: "acme.org/test", Version: "1.0.0"},
			},
			Provider: descruntime.Provider{Name: "acme"},
		},
	}
	for _, algo := range []string{jsonv1.Algorithm, v4alpha1.Algorithm, signing.DefaultNormalisationAlgorithm} {
		logs.Reset()
		generated, err := signing.GenerateDigest(t.Context(), desc, slog.New(slog.DiscardHandler), algo, crypto.SHA256.String())
		r.NoError(err)
		r.NoError(verifyNormalizedPin(t.Context(), desc, generated))
		if algo == signing.DefaultNormalisationAlgorithm {
			r.Empty(logs.String(), algo)
			continue
		}
		r.Contains(logs.String(), "older normalisation algorithm", algo)
		r.Contains(logs.String(), "normalisationAlgorithm="+algo, algo)
		r.Contains(logs.String(), "component=acme.org/test", algo)
	}
}
