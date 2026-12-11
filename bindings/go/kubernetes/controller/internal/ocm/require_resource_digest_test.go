package ocm_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
)

var _ = Describe("RequireResourceDigest", func() {
	const value = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

	DescribeTable("classifies the recorded digest",
		func(digest *descriptor.Digest, wantErr string) {
			res := &descriptor.Resource{Digest: digest}
			res.Name = "data"
			var before descriptor.Digest
			if digest != nil {
				before = *digest
			}

			err := ocm.RequireResourceDigest(res)

			if wantErr == "" {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
			}
			if digest != nil {
				Expect(*res.Digest).To(Equal(before), "the recorded digest must not be changed")
			}
		},
		Entry("a complete digest",
			&descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: value}, ""),
		Entry("no normalisation algorithm",
			&descriptor.Digest{HashAlgorithm: "SHA-256", Value: value}, ""),
		// The verification that follows rejects a normalisation algorithm it does not support.
		Entry("an unsupported normalisation algorithm",
			&descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "unknownDigest/v1", Value: value}, ""),
		Entry("no digest", nil, "has no digest to verify"),
		Entry("an empty digest", &descriptor.Digest{}, "has no digest to verify"),
		Entry("only a normalisation algorithm",
			&descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1}, "has no digest to verify"),
		Entry("a digest excluded from the signature",
			&descriptor.Digest{HashAlgorithm: descriptor.NoDigest, NormalisationAlgorithm: descriptor.ExcludeFromSignature, Value: descriptor.NoDigest},
			"has no digest to verify"),
		// Either marker alone excludes, also next to a real value.
		Entry("only the NO-DIGEST hash algorithm",
			&descriptor.Digest{HashAlgorithm: descriptor.NoDigest}, "has no digest to verify"),
		Entry("the EXCLUDE-FROM-SIGNATURE normalisation with a real value",
			&descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.ExcludeFromSignature, Value: value},
			"has no digest to verify"),
		Entry("a hash algorithm without a value",
			&descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1}, "has an invalid digest"),
		Entry("a value without a hash algorithm",
			&descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: value}, "has an invalid digest"),
		Entry("a malformed value",
			&descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: "abc"}, "has an invalid digest"),
		Entry("an unsupported hash algorithm",
			&descriptor.Digest{HashAlgorithm: "MD5", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: value}, "has an invalid digest"),
	)
})
