package compref

import (
	"fmt"

	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// VersionValidationPolicy controls how Parse treats a version that no scheme
// of the versioning registry accepts.
type VersionValidationPolicy string

const (
	// VersionValidationPolicyAlways rejects a version that no scheme accepts
	// with ErrInvalidVersion. It is the default; the zero value means Always.
	VersionValidationPolicyAlways VersionValidationPolicy = "Always"
	// VersionValidationPolicyNever logs a warning for a version that no scheme
	// accepts and returns the reference anyway.
	VersionValidationPolicyNever VersionValidationPolicy = "Never"
)

type Options struct {
	// CTFAccessMode specifies the access mode for any CTF created from Parse
	CTFAccessMode ctf.AccessMode

	// VersioningRegistry validates the version of a reference. If nil,
	// versioning.Default() (loose semver) is used.
	VersioningRegistry *versioning.Registry

	// VersionValidationPolicy controls what happens when VersioningRegistry
	// rejects the version. If empty, VersionValidationPolicyAlways is used.
	VersionValidationPolicy VersionValidationPolicy
}

func (o *Options) Apply(opts *Options) error {
	if o != nil {
		*opts = *o
	}
	return nil
}

func NewOptions(opts ...Option) (*Options, error) {
	var options Options
	for _, opt := range opts {
		if err := opt.Apply(&options); err != nil {
			return nil, err
		}
	}
	return &options, nil
}

type Option interface {
	Apply(*Options) error
}

type OptionFunc func(*Options) error

func (f OptionFunc) Apply(opts *Options) error {
	return f(opts)
}

func WithCTFAccessMode(mode ctf.AccessMode) Option {
	return OptionFunc(func(opts *Options) error {
		opts.CTFAccessMode = mode
		return nil
	})
}

// WithVersioningRegistry sets the registry the version of a reference is
// validated against. A nil registry selects versioning.Default().
func WithVersioningRegistry(registry *versioning.Registry) Option {
	return OptionFunc(func(opts *Options) error {
		opts.VersioningRegistry = registry
		return nil
	})
}

// WithVersionValidationPolicy sets how a version that no scheme accepts is
// treated. An empty policy means VersionValidationPolicyAlways; an unknown
// policy is an error.
func WithVersionValidationPolicy(policy VersionValidationPolicy) Option {
	return OptionFunc(func(opts *Options) error {
		switch policy {
		case "":
			opts.VersionValidationPolicy = VersionValidationPolicyAlways
			return nil
		case VersionValidationPolicyAlways, VersionValidationPolicyNever:
			opts.VersionValidationPolicy = policy
			return nil
		default:
			return fmt.Errorf("unknown version validation policy %q (expected %q or %q)",
				policy, VersionValidationPolicyAlways, VersionValidationPolicyNever)
		}
	})
}
