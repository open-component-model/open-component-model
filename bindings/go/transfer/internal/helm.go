package internal

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmv1alpha1 "ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1/meta"
)

// processHelm fetches a Helm chart as an OCI artifact. A chart from an oci:// repository is
// copied unchanged (GetHelmChartOCIArtifact) when the copy keeps its digest; any other chart
// is downloaded and converted to an OCI artifact. With an empty ociImageReference the
// artifact is embedded as a local blob in the target; otherwise it is pushed as a separate
// OCI artifact to ociImageReference.
func processHelm(ctx context.Context, resource v2.Resource, access *helmv1.Helm, id string, val *discoveryValue, tgd *transformv1alpha1.TransformationGraphDefinition, toSpec runtime.Typed, resourceTransformIDs map[int]string, i int, ociImageReference string) error {
	if err := checkHelmDigestKept(ctx, resource, access, val); err != nil {
		return err
	}
	if err := checkHelmOCIVersion(resource, access, val); err != nil {
		return err
	}

	resourceIdentity := resource.ToIdentity()
	resourceID := identityToTransformationID(resourceIdentity)
	getResourceID := fmt.Sprintf("%sGet%s", id, resourceID)
	convertResourceID := fmt.Sprintf("%sConvert%s", id, resourceID)
	addResourceID := fmt.Sprintf("%sAdd%s", id, resourceID)

	unstructured, err := runtime.UnstructuredFromMixedData(map[string]any{
		"resource": resource,
	})
	if err != nil {
		return fmt.Errorf("cannot create unstructured spec for helm get transformation: %w", err)
	}

	// artifactID names the step whose output.file (an OCI layout) and output.resource the
	// add step takes.
	artifactID := convertResourceID
	if copiesHelmUnchanged(resource, access) {
		// No repack: it could not rebuild the manifest `helm push` wrote, so the recorded
		// ociArtifactDigest/v1 would no longer match.
		tgd.Transformations = append(tgd.Transformations, transformv1alpha1.GenericTransformation{
			TransformationMeta: meta.TransformationMeta{
				Type:  helmv1alpha1.GetHelmChartOCIArtifactV1alpha1,
				ID:    getResourceID,
				Label: getLabel(&val.Descriptor.Component, resource.Name),
			},
			Spec: unstructured,
		})
		artifactID = getResourceID
	} else {
		tgd.Transformations = append(tgd.Transformations, helmGetAndConvert(resource.Name, getResourceID, convertResourceID, unstructured, val)...)
	}

	var addResourceTransform transformv1alpha1.GenericTransformation
	if ociImageReference != "" {
		addResourceTransform = ociAddArtifact(addResourceID, artifactID, ociImageReference, addLabel(&val.Descriptor.Component, resource.Name, "OCIArtifact", toSpec))
	} else {
		if addResourceTransform, err = uploadAsLocalResource(toSpec, val.Descriptor.Component.Name, val.Descriptor.Component.Version, addResourceID, artifactID, fmt.Sprintf("${%s.output.resource.access.imageReference}", artifactID), addLabel(&val.Descriptor.Component, resource.Name, "LocalBlob", toSpec)); err != nil {
			return fmt.Errorf("failed to create oci upload as local resource transformation: %w", err)
		}
	}

	tgd.Transformations = append(tgd.Transformations, addResourceTransform)

	// Track this resource's transformation
	resourceTransformIDs[i] = addResourceID

	return nil
}

// helmGetAndConvert returns the transformations that download a chart and convert it to
// an OCI artifact.
func helmGetAndConvert(resourceName, getResourceID, convertResourceID string, spec *runtime.Unstructured, val *discoveryValue) []transformv1alpha1.GenericTransformation {
	return []transformv1alpha1.GenericTransformation{
		{
			TransformationMeta: meta.TransformationMeta{
				Type:  helmv1alpha1.GetHelmChartV1alpha1,
				ID:    getResourceID,
				Label: getLabel(&val.Descriptor.Component, resourceName),
			},
			Spec: spec,
		},
		{
			TransformationMeta: meta.TransformationMeta{
				Type:  helmv1alpha1.ConvertHelmToOCIV1alpha1,
				ID:    convertResourceID,
				Label: convertLabel(&val.Descriptor.Component, resourceName),
			},
			Spec: &runtime.Unstructured{Data: map[string]any{
				"resource":  fmt.Sprintf("${%s.output.resource}", getResourceID),
				"chartFile": fmt.Sprintf("${%s.output.chartFile}", getResourceID),
				"provFile":  fmt.Sprintf("${%s.output.?provFile}", getResourceID),
			}},
		},
	}
}

// isOCIHelmRepository reports whether the chart of access is stored in an OCI registry.
func isOCIHelmRepository(access *helmv1.Helm) bool {
	return strings.HasPrefix(access.HelmRepository, "oci://")
}

// checkHelmOCIVersion fails for a chart from an oci:// repository without a version: the
// copy resolves the chart by its tag, and a reference without one names no chart.
func checkHelmOCIVersion(resource v2.Resource, access *helmv1.Helm, val *discoveryValue) error {
	if !isOCIHelmRepository(access) || access.GetVersion() != "" {
		return nil
	}
	component := val.Descriptor.Component
	return fmt.Errorf("helm chart resource %q of %s:%s from OCI repository %q has no chart version",
		resource.Name, component.Name, component.Version, access.HelmRepository)
}

// hasHelmDigest reports whether resource carries a digest.
func hasHelmDigest(resource v2.Resource) bool {
	d := resource.Digest
	return d != nil && (d.NormalisationAlgorithm != "" || d.Value != "")
}

// copiesHelmUnchanged reports whether the chart is copied as the OCI artifact it is stored
// as. That needs an oci:// repository and a digest that names the manifest, or none: any
// other digest is the hash of the .tgz, which only the download of the chart verifies.
func copiesHelmUnchanged(resource v2.Resource, access *helmv1.Helm) bool {
	return isOCIHelmRepository(access) &&
		(!hasHelmDigest(resource) || resource.Digest.NormalisationAlgorithm == descriptor.OCIArtifactDigestV1)
}

// checkHelmDigestKept handles a chart whose recorded digest the copy to OCI cannot keep.
//
// The copy keeps only an ociArtifactDigest/v1: any other digest, such as a
// genericBlobDigest/v1 (the hash of the .tgz), does not match the OCI artifact, and the
// conversion of a chart from an HTTP(S) repository fills in a missing digest. A signature
// covers the resource digests, also the signature of a component version that references
// this one with a digest (see markCoveredBySignature). There the transfer fails here, before
// it copies anything: the copy would succeed and the signature would no longer verify on the
// target. Without a signature the copy goes on and records the digest of the new OCI
// artifact, and a warning says that a recorded digest is replaced.
//
// An ociArtifactDigest/v1 of a chart from an HTTP(S) repository stays valid only with the
// helmv1.LabelOCICreated label (see checkHelmOCICreated).
func checkHelmDigestKept(ctx context.Context, resource v2.Resource, access *helmv1.Helm, val *discoveryValue) error {
	component := val.Descriptor.Component
	hasDigest := hasHelmDigest(resource)
	switch {
	case hasDigest && resource.Digest.NormalisationAlgorithm == descriptor.OCIArtifactDigestV1:
		return checkHelmOCICreated(resource, access, val)
	case !hasDigest && isOCIHelmRepository(access):
		return nil
	case val.CoveredBySignature:
		recorded := "no digest"
		if hasDigest {
			recorded = fmt.Sprintf("a %s digest", resource.Digest.NormalisationAlgorithm)
		}
		return fmt.Errorf("helm chart resource %q of %s:%s carries %s and is covered by a signature, its own or that of a component version that references it, "+
			"and a copy to OCI cannot keep it, only %s: "+
			"transfer without --copy-resources, or create the component version again with a current ocm",
			resource.Name, component.Name, component.Version, recorded, descriptor.OCIArtifactDigestV1)
	case hasDigest:
		slog.WarnContext(ctx, "the copy of the helm chart to OCI cannot keep the recorded digest and replaces it",
			"component", component.Name, "version", component.Version, "resource", resource.Name,
			"normalisationAlgorithm", resource.Digest.NormalisationAlgorithm)
	}
	return nil
}

// checkHelmOCICreated fails for a chart from an HTTP(S) repository with an
// ociArtifactDigest/v1 digest whose helmv1.LabelOCICreated label is missing or does not
// parse. Its download rebuilds the manifest with that date to verify the digest, so without
// it any copy of the chart fails, and it is checked before anything is copied.
func checkHelmOCICreated(resource v2.Resource, access *helmv1.Helm, val *discoveryValue) error {
	if isOCIHelmRepository(access) || resource.Digest == nil || resource.Digest.NormalisationAlgorithm != descriptor.OCIArtifactDigestV1 {
		return nil
	}
	if err := checkOCICreatedLabel(resource.Labels); err != nil {
		component := val.Descriptor.Component
		return fmt.Errorf("helm chart resource %q of %s:%s carries a %s digest, but the copy cannot rebuild its manifest: %w: "+
			"transfer without --copy-resources, or set the label back to the value it was created with",
			resource.Name, component.Name, component.Version, descriptor.OCIArtifactDigestV1, err)
	}
	return nil
}

// checkOCICreatedLabel fails when labels carry no helmv1.LabelOCICreated label or one that
// does not parse: the conversion needs its date to rebuild the manifest.
func checkOCICreatedLabel(labels []v2.Label) error {
	for _, l := range labels {
		if l.Name == helmv1.LabelOCICreated {
			_, err := helmv1.ParseOCICreated(l.Value)
			return err
		}
	}
	return fmt.Errorf("label %s is missing", helmv1.LabelOCICreated)
}
