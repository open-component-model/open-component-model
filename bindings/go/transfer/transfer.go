package transfer

import (
	"context"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/internal/telemetry"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer/internal"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
)

// BuildGraphDefinition constructs a [transformv1alpha1.TransformationGraphDefinition] that
// describes how to transfer component versions between repositories.
//
// cfg carries the declarative transfer settings. A nil cfg resolves to the
// defaults: no recursion.
//
// uploaders select the resources to move and are evaluated in declaration order:
// the first uploader whose match selects a resource handles it, and a selected
// uploader that cannot handle the resource fails the build. A resource no uploader
// selects follows the baseline: local blobs are copied as local blobs, everything
// else stays by reference. How a resource no uploader selects is reported is
// decided by cfg.UnmatchedResourcePolicy (Ignore, Warn by default, Fail).
//
// Each [Mapping] pairs source components with a target repository and a
// resolver, enabling N:M routing where different sources feed different
// targets.
func BuildGraphDefinition(
	ctx context.Context,
	cfg *transferv1alpha1.Config,
	uploaders []transferv1alpha1.UploaderConfig,
	mappings ...Mapping,
) (_ *transformv1alpha1.TransformationGraphDefinition, err error) {
	ctx, span := otel.Tracer(ScopeName).Start(ctx, SpanBuildGraphDefinition,
		trace.WithAttributes(attribute.Int(AttrMappings, len(mappings))))
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid transfer config: %w", err)
	}
	for i, u := range uploaders {
		if v, ok := u.(runtime.Validatable); ok {
			if err := v.Validate(); err != nil {
				return nil, fmt.Errorf("invalid uploader config at index %d: %w", i, err)
			}
		}
	}

	resolved := transferv1alpha1.Config{}
	if cfg != nil {
		resolved = *cfg
	}

	roots, err := collectTransferRoots(ctx, mappings)
	if err != nil {
		return nil, err
	}

	slog.DebugContext(ctx, "building transfer graph definition",
		"roots", len(roots),
		"recursive", resolved.Recursive,
		"unmatchedResourcePolicy", resolved.UnmatchedResourcePolicy.Normalize(),
		"uploaders", len(uploaders))

	return internal.BuildGraphDefinition(ctx, roots, resolved, uploaders)
}

func collectTransferRoots(ctx context.Context, mappings []Mapping) (_ map[string]internal.TransferRoot, err error) {
	ctx, span := otel.Tracer(ScopeName).Start(ctx, SpanCollectTransferRoots,
		trace.WithAttributes(attribute.Int(AttrMappings, len(mappings))))
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()

	if len(mappings) == 0 {
		return nil, fmt.Errorf("no transfer mappings specified")
	}

	type rootData struct {
		targets  []runtime.Typed
		resolver resolvers.ComponentVersionRepositoryResolver
		digest   *descriptor.Digest
	}

	byKey := make(map[string]*rootData)

	for i, m := range mappings {
		if m.Target == nil {
			return nil, fmt.Errorf("mapping %d has no target", i)
		}
		if m.Resolver == nil {
			return nil, fmt.Errorf("mapping %d has no resolver", i)
		}

		ids, err := resolveMapping(ctx, &m)
		if err != nil {
			return nil, fmt.Errorf("mapping %d: %w", i, err)
		}

		slog.DebugContext(ctx, "resolved transfer mapping",
			"mapping", i,
			"components", len(ids),
			"target", fmt.Sprintf("%T", m.Target))

		for _, id := range ids {
			key := id.String()
			rd, exists := byKey[key]
			if !exists {
				rd = &rootData{resolver: m.Resolver}
				byKey[key] = rd
			} else if rd.resolver != m.Resolver {
				return nil, fmt.Errorf("conflicting resolvers for component %s: each component must use the same resolver across all mappings", key)
			}
			if id.Digest != nil {
				if rd.digest != nil && *rd.digest != *id.Digest {
					return nil, fmt.Errorf("conflicting digests for component %s: each component must be pinned to the same digest across all mappings", key)
				}
				rd.digest = id.Digest
			}
			rd.targets = internal.AppendUniqueRepositories(rd.targets, []runtime.Typed{m.Target})
		}
	}

	roots := make(map[string]internal.TransferRoot, len(byKey))
	for key, rd := range byKey {
		roots[key] = internal.TransferRoot{
			RootComponentKey: key,
			Targets:          rd.targets,
			SourceResolver:   rd.resolver,
			ExpectedDigest:   rd.digest,
		}
	}
	span.SetAttributes(attribute.Int(AttrRoots, len(roots)))
	return roots, nil
}

func resolveMapping(ctx context.Context, m *Mapping) (ids []ComponentID, err error) {
	ctx, span := otel.Tracer(ScopeName).Start(ctx, SpanResolveMapping)
	defer span.End()
	defer func() {
		span.SetAttributes(attribute.Int(AttrComponents, len(ids)))
		telemetry.FailSpan(span, err)
	}()

	if m.ComponentLister != nil && len(m.Components) > 0 {
		return nil, fmt.Errorf("cannot combine Components with ComponentLister in the same mapping")
	}

	if m.ComponentLister != nil {
		if err := m.ComponentLister.ListComponentVersions(ctx, func(batch []ComponentID) error {
			ids = append(ids, batch...)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("listing components failed: %w", err)
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("component lister returned no components")
		}
		return ids, nil
	}

	if len(m.Components) == 0 {
		return nil, fmt.Errorf("no components specified in mapping")
	}
	return m.Components, nil
}
