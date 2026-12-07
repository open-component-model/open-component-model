package v1alpha1

import (
	"ocm.software/open-component-model/bindings/go/runtime"
)

const ConfigType = "RSASigningConfiguration"

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewUnversionedType(ConfigType),
		runtime.NewVersionedType(ConfigType, Version),
	)
}

// Config defines configuration for signing based on AlgorithmRSASSAPSS or AlgorithmRSASSAPKCS1V15.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// Type identifies this configuration object’s runtime type.
	// +ocm:jsonschema-gen:enum=RSASigningConfiguration/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=RSASigningConfiguration
	Type runtime.Type `json:"type"`

	SignatureEncodingPolicy SignatureEncodingPolicy `json:"signatureEncodingPolicy,omitempty"`

	SignatureAlgorithm SignatureAlgorithm `json:"signatureAlgorithm,omitempty"`

	// CertificateSubject restricts which certificate may sign a PEM signature.
	// It is a distinguished name in RFC 2253 form, for example
	// "CN=OCM Release Signing Key,O=Acme". Verification fails unless the subject
	// of the leaf certificate contains every attribute it names, so "O=Acme"
	// accepts any certificate whose subject has O=Acme. This matches how OCM v1
	// matched --issuer. Mutually exclusive with CertificateSubjectRegexp.
	// A signature without a certificate, such as a plain signature, fails
	// verification when this is set, because there is no subject to check.
	// Only used for verification. Without CertificateSubject or
	// CertificateSubjectRegexp, verification fails unless the credentials
	// supply the root CA: the system roots trust every public CA.
	CertificateSubject string `json:"certificateSubject,omitempty"`

	// CertificateSubjectRegexp restricts which certificate may sign a PEM
	// signature. It is a Go regular expression that must match the whole
	// subject of the leaf certificate in RFC 2253 form, the value OCM records
	// as the signature's issuer, for example "CN=release-bot-1,O=Acme,C=DE".
	// Separators inside a value are escaped, as in "O=Acme\, Inc.", so a
	// "." or "[^,]" can also match the inside of another attribute's value:
	// prefer CertificateSubject where it is enough.
	// Mutually exclusive with CertificateSubject. A signature without a
	// certificate, such as a plain signature, fails verification when this is
	// set. Only used for verification.
	CertificateSubjectRegexp string `json:"certificateSubjectRegexp,omitempty"`
}

func (cfg *Config) GetSignatureEncodingPolicy() SignatureEncodingPolicy {
	if cfg == nil || cfg.SignatureEncodingPolicy == "" {
		return SignatureEncodingPolicyDefault
	}
	return cfg.SignatureEncodingPolicy
}

func (cfg *Config) GetSignatureAlgorithm() SignatureAlgorithm {
	if cfg == nil || cfg.SignatureAlgorithm == "" {
		return AlgorithmRSASSAPSS
	}
	return cfg.SignatureAlgorithm
}

func (cfg *Config) GetDefaultMediaType() string {
	switch cfg.GetSignatureAlgorithm() {
	case AlgorithmRSASSAPSS:
		return MediaTypePlainRSASSAPSS
	case AlgorithmRSASSAPKCS1V15:
		return MediaTypePlainRSASSAPKCS1V15
	default:
		return ""
	}
}
