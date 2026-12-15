package ocm

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/pkg/configuration"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// IsLocalResource reports whether res is stored with its component version and is read
// through the component version repository.
func IsLocalResource(res *descriptor.Resource) bool {
	return v2.IsLocalBlob(res.Access) || ociaccess.IsRelativeOCIReference(res.Access)
}

// VerifyLocalResource checks the content of res, a local resource of desc, against the
// digest res records. It is only downloaded if the repository cannot check it against
// what it is stored under (see [repository.VerifyLocalResource]).
func VerifyLocalResource(ctx context.Context, resolver *resolution.Resolver, opts *resolution.Options, desc *descriptor.Descriptor, res *descriptor.Resource) error {
	repoResolver, err := resolver.RepositoryResolver(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to create repository resolver: %w", err)
	}
	name, version := desc.Component.Name, desc.Component.Version
	repo, err := repoResolver.GetComponentVersionRepositoryForComponent(ctx, name, version)
	if err != nil {
		return fmt.Errorf("failed to get repository for component %s:%s: %w", name, version, err)
	}
	if err := repository.VerifyLocalResource(ctx, repo, name, version, res); err != nil {
		return fmt.Errorf("failed to verify local resource %q: %w", res.Name, err)
	}
	return nil
}

// VerifyResource verifies and processes the resource digest using the appropriate digest processor plugin.
func VerifyResource(ctx context.Context, pm *manager.PluginManager, resource *descriptor.Resource, cfg *configuration.Configuration) (*descriptor.Resource, error) {
	logger := log.FromContext(ctx)
	logger.V(1).Info("processing resource digest")

	if resource.Access == nil {
		return nil, fmt.Errorf("resource %q has no access and cannot be verified", resource.Name)
	}
	digestProcessor, err := pm.DigestProcessorRegistry.GetPlugin(ctx, resource.Access)
	if err != nil {
		return nil, fmt.Errorf("resource %q of access type %s cannot be verified, set verificationPolicy Never to skip verification: %w",
			resource.Name, resource.Access.GetType(), err)
	}

	var creds runtime.Typed
	if cfg != nil {
		id, err := digestProcessor.GetResourceDigestProcessorCredentialConsumerIdentity(ctx, resource)
		if err != nil {
			return nil, fmt.Errorf("failed getting digest processor identity: %w", err)
		}

		credGraph, err := setup.NewCredentialGraph(ctx, cfg.Config, setup.CredentialGraphOptions{
			PluginManager: pm,
			Logger:        &logger,
		})
		if err != nil {
			return nil, fmt.Errorf("failed creating credential graph: %w", err)
		}

		creds, err = credGraph.Resolve(ctx, id)
		if err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return nil, fmt.Errorf("failed resolving credentials for digest processor: %w", err)
		}
	}

	// Process resource digest will also verify the digest if already present
	digestResource, err := digestProcessor.ProcessResourceDigest(ctx, resource, creds)
	if err != nil {
		return nil, fmt.Errorf("failed processing resource digest: %w", err)
	}

	return digestResource, nil
}

// RequireResourceDigest enforces the Resource "Always" policy: res must record a digest. Without
// one, verification would compare the content with a digest derived from that same content.
//
// The hash algorithm and the value must both be set and parse. A digest that keeps the content
// out of the signature ("NO-DIGEST"/"EXCLUDE-FROM-SIGNATURE") is not one to verify against. The
// normalisation algorithm is not checked here: the verification that follows rejects one it does
// not support.
func RequireResourceDigest(res *descriptor.Resource) error {
	parsed, err := integrity.ParseDigest(res.Digest)
	if err != nil {
		return fmt.Errorf("resource %q has an invalid digest: %w", res.Name, err)
	}
	if parsed == "" {
		return fmt.Errorf("resource %q has no digest to verify, set verificationPolicy Never on the Resource to skip verification", res.Name)
	}
	return nil
}

// ErrUnverifiedReference is returned together with the resolved descriptor when a component reference on the
// reference path records no digest, so the component version it points to is not verified against its parent.
var ErrUnverifiedReference = errors.New("component reference not verified")

// ResolveReferencePath walks a reference path from a parent component version to a final component version.
// It returns the final descriptor and repository spec.
// Each referenced component version is integrity-checked against the digest of its reference; a partial digest is
// rejected. A reference without a digest is resolved unverified and reported in an error wrapping
// ErrUnverifiedReference, returned together with the final descriptor and repository spec.
func ResolveReferencePath(
	ctx context.Context,
	resolver *resolution.Resolver,
	parentDesc *descriptor.Descriptor,
	referencePath []runtime.Identity,
	opts *resolution.Options,
) (*descriptor.Descriptor, runtime.Typed, error) {
	logger := log.FromContext(ctx)

	if len(referencePath) == 0 {
		return parentDesc, opts.RepositorySpec, nil
	}

	currentDesc := parentDesc
	var unverified error
	for i, refIdentity := range referencePath {
		logger.V(1).Info("resolving reference", "step", i+1, "identity", refIdentity)

		matchedRef := findMatchingReference(currentDesc, refIdentity)
		if matchedRef == nil {
			return nil, nil, fmt.Errorf("component reference with identity %v not found in component %s:%s at reference path step %d",
				refIdentity, currentDesc.Component.Name, currentDesc.Component.Version, i+1)
		}

		dig, err := extractDigest(matchedRef)
		if err != nil {
			return nil, nil, fmt.Errorf("reference path step %d: %w", i+1, err)
		}
		if dig == nil {
			unverified = errors.Join(unverified, fmt.Errorf("%w: reference path step %d: component reference %s:%s records no digest, so %s:%s is not verified against its parent",
				ErrUnverifiedReference, i+1, matchedRef.Name, matchedRef.Version, matchedRef.Component, matchedRef.Version))
		}

		refDesc, err := resolver.GetComponentVersion(ctx, opts, resolution.Verification{Digest: dig},
			matchedRef.Component, matchedRef.Version)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get referenced component version %s:%s: %w",
				matchedRef.Component, matchedRef.Version, err)
		}

		currentDesc = refDesc
	}

	return currentDesc, opts.RepositorySpec, unverified
}

func findMatchingReference(desc *descriptor.Descriptor, identity runtime.Identity) *descriptor.Reference {
	for j, ref := range desc.Component.References {
		if identity.Match(ref.ToIdentity(), IdentityFuncIgnoreVersion()) {
			return &desc.Component.References[j]
		}
	}
	return nil
}

// extractDigest returns the digest of ref, or nil if ref records none. By analogy to ADR 0033 (proposed, written for
// resources), a digest must be complete or absent, so a partially set digest is an error. Unlike for resources, a
// missing normalisation algorithm makes a reference digest partial: a descriptor digest cannot be checked without it.
func extractDigest(ref *descriptor.Reference) (*v2.Digest, error) {
	d := ref.Digest
	switch {
	case d.HashAlgorithm == "" && d.NormalisationAlgorithm == "" && d.Value == "":
		return nil, nil
	case d.HashAlgorithm != "" && d.NormalisationAlgorithm != "" && d.Value != "":
		return &v2.Digest{
			HashAlgorithm:          d.HashAlgorithm,
			NormalisationAlgorithm: d.NormalisationAlgorithm,
			Value:                  d.Value,
		}, nil
	default:
		return nil, fmt.Errorf("digest of component reference %s:%s is incomplete (hashAlgorithm %q, normalisationAlgorithm %q, value %q): "+
			"a digest must be complete or absent", ref.Name, ref.Version, d.HashAlgorithm, d.NormalisationAlgorithm, d.Value)
	}
}

// IdentityFuncIgnoreVersion is a custom identity matching function that ignores the "version" field if it is not set.
func IdentityFuncIgnoreVersion() runtime.IdentityMatchingChainFn {
	return func(i, o runtime.Identity) bool {
		version, ok := i["version"]
		if !ok || version == "" {
			delete(o, "version")
		}
		return runtime.IdentityEqual(i, o)
	}
}
