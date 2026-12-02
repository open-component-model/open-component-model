package resolution

import (
	"context"
	"crypto"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	"ocm.software/open-component-model/bindings/go/signing/tsa"
	tsacredentialsv1alpha1 "ocm.software/open-component-model/bindings/go/signing/tsa/spec/credentials/v1alpha1"
)

// verifyTimestamp verifies the RFC 3161 timestamp of a signature and returns the time it attests. trusted is true
// only when the token chains to TSA roots from the Component's configuration. A timestamp from the OCM v1 CLI is
// never trusted: it covers only the descriptor digest, which exists before the signature.
func verifyTimestamp(ctx context.Context, desc *descriptor.Descriptor, signature descriptor.Signature, graph credentials.Resolver) (time.Time, bool, error) {
	if signature.Timestamp == nil {
		return time.Time{}, false, nil
	}
	logger := log.FromContext(ctx).WithValues("signature", signature.Name)

	var roots *x509.CertPool
	if graph != nil {
		var err error
		if roots, err = tsaRootPool(ctx, graph, tsaURLLabel(ctx, desc, signature.Name)); err != nil {
			return time.Time{}, false, err
		}
	}
	if roots == nil {
		logger.Info("verifying TSA timestamp without root certificates, only its structure is checked; configure a TSA/v1alpha1 entry with rootCertsPEM to trust it")
	}

	legacy := tsa.IsLegacyPEM([]byte(signature.Timestamp.Value))
	der, hash, imprint, err := timestampTokenAndImprint(signature, legacy)
	if err != nil {
		return time.Time{}, false, err
	}
	signedAt, trusted, err := tsa.Verify(der, hash, imprint, roots)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("verifying TSA timestamp: %w", err)
	}
	if trusted && legacy {
		logger.Info("not using the time of an OCM v1 timestamp for certificate validation, it covers only the descriptor digest")
		trusted = false
	}

	logger.V(1).Info("TSA timestamp verified", "time", signedAt, "trusted", trusted)
	return signedAt, trusted, nil
}

// timestampTokenAndImprint returns the DER token and the imprint it must cover: the signature value, or for an
// OCM v1 token the descriptor digest.
func timestampTokenAndImprint(signature descriptor.Signature, legacy bool) ([]byte, crypto.Hash, []byte, error) {
	value := []byte(signature.Timestamp.Value)
	if legacy {
		hash, err := signing.GetSupportedHash(signature.Digest.HashAlgorithm)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("preparing TSA verification: %w", err)
		}
		der, err := tsa.FromLegacyPEM(value)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("parsing OCM v1 timestamp: %w", err)
		}
		digest, err := hex.DecodeString(signature.Digest.Value)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("decoding signature digest for OCM v1 timestamp: %w", err)
		}
		return der, hash, digest, nil
	}
	der, err := tsa.FromPEM(value)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("parsing TSA timestamp: %w", err)
	}
	hash, imprint, err := tsa.SignatureImprint(signature.Digest.HashAlgorithm, []byte(signature.Signature.Value))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("preparing TSA verification: %w", err)
	}
	return der, hash, imprint, nil
}

// tsaURLLabel returns the TSA URL the signer recorded. The label is unsigned: it only selects among the roots the
// Component's configuration provides.
func tsaURLLabel(ctx context.Context, desc *descriptor.Descriptor, signatureName string) string {
	labelName := tsa.TSAURLLabelPrefix + signatureName
	idx := slices.IndexFunc(desc.Component.Labels, func(l descriptor.Label) bool { return l.Name == labelName })
	if idx < 0 {
		return ""
	}
	var tsaURL string
	if err := desc.Component.Labels[idx].GetValue(&tsaURL); err != nil {
		log.FromContext(ctx).Info("ignoring unparsable TSA URL label", "label", labelName, "error", err.Error())
		return ""
	}
	return tsaURL
}

// tsaRootPool resolves TSA root certificates, trying the identity of tsaURL before the generic TSA/v1alpha1
// identity. Roots must be inline: a rootCertsPEMFile path would be read on the controller pod, but it is chosen by
// whoever writes the Component's configuration.
func tsaRootPool(ctx context.Context, graph credentials.Resolver, tsaURL string) (*x509.CertPool, error) {
	candidates := []string{tsaURL}
	if tsaURL != "" {
		candidates = append(candidates, "")
	}
	for _, candidate := range candidates {
		id, err := tsa.TSAConsumerIdentity(candidate)
		if err != nil {
			log.FromContext(ctx).Info("ignoring unparsable TSA URL for credential lookup", "error", err.Error())
			continue
		}
		creds, err := graph.Resolve(ctx, id)
		if errors.Is(err, credentials.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolving TSA credentials: %w", err)
		}
		typed, err := tsacredentialsv1alpha1.ConvertToTSACredentials(creds)
		if err != nil {
			return nil, fmt.Errorf("converting TSA credentials: %w", err)
		}
		if typed.RootCertsPEMFile != "" {
			return nil, errors.New("rootCertsPEMFile is not supported by the controller, set the TSA root certificates inline in rootCertsPEM")
		}
		pool, err := tsa.RootCertPoolFromCredentials(typed)
		if err != nil {
			return nil, fmt.Errorf("loading TSA root certificates: %w", err)
		}
		if pool != nil {
			return pool, nil
		}
	}
	return nil, nil
}
