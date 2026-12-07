package internal

import (
	"fmt"
	"strings"

	"helm.sh/helm/v4/pkg/registry"

	filev1alpha1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmv1alpha1 "ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1/meta"
)

// isHTTPHelmChart reports whether access points at a classic HTTP(S) chart repository
// rather than an oci:// registry. The helm digest processor makes the same split: for an
// HTTP chart it records genericBlobDigest/v1 of the chart tgz.
func isHTTPHelmChart(access *helmv1.Helm) bool {
	return !strings.HasPrefix(access.HelmRepository, "oci://")
}

// appendGetHelmChartTransform appends the GetHelmChart transformation that downloads the
// chart of resource, and its provenance file if there is one, into file buffers.
func appendGetHelmChartTransform(tgd *transformv1alpha1.TransformationGraphDefinition, resource v2.Resource, val *discoveryValue, getResourceID string) error {
	unstructured, err := runtime.UnstructuredFromMixedData(map[string]any{
		"resource": resource,
	})
	if err != nil {
		return fmt.Errorf("cannot create unstructured spec for GetHelmChartV1alpha1 transformation: %w", err)
	}
	tgd.Transformations = append(tgd.Transformations, transformv1alpha1.GenericTransformation{
		TransformationMeta: meta.TransformationMeta{
			Type:  helmv1alpha1.GetHelmChartV1alpha1,
			ID:    getResourceID,
			Label: getLabel(&val.Descriptor.Component, resource.Name),
		},
		Spec: unstructured,
	})
	return nil
}

// processHTTPHelm copies a chart from an HTTP(S) chart repository into a local blob as its
// tgz, byte for byte. The OCI uploader does not upload such a chart. The
// recorded digest of such a chart is genericBlobDigest/v1 of the tgz. Converting the chart
// to an OCI artifact would replace that digest and break a signature over the component
// version. The provenance file is not copied.
//
// The build fails before the download when the digest has a normalisation other than
// genericBlobDigest/v1. The local blob store keeps a complete digest of that kind as is, so
// the copy would carry a digest that does not match its blob. An incomplete one the store
// rejects. A digest without a normalisation passes: the store completes it as
// genericBlobDigest/v1 and checks a set value against the tgz. The exclude-from-signature
// marker passes too: it is copied as is, and no content is checked against it.
func processHTTPHelm(resource v2.Resource, id string, val *discoveryValue, tgd *transformv1alpha1.TransformationGraphDefinition, toSpec runtime.Typed, resourceTransformIDs map[int]string, i int) error {
	resourceIdentity := resource.ToIdentity()
	if d := resource.Digest; d != nil && !isExcludedFromSignature(d) && d.NormalisationAlgorithm != "" && d.NormalisationAlgorithm != descriptor.GenericBlobDigestV1 {
		return fmt.Errorf("helm chart %s from an HTTP repository is copied as a local blob, but its digest uses normalisation %q instead of %q",
			resourceIdentity, d.NormalisationAlgorithm, descriptor.GenericBlobDigestV1)
	}

	resourceID := identityToTransformationID(resourceIdentity)
	getResourceID := fmt.Sprintf("%sGet%s", id, resourceID)
	addResourceID := fmt.Sprintf("%sAdd%s", id, resourceID)

	if err := appendGetHelmChartTransform(tgd, resource, val, getResourceID); err != nil {
		return err
	}

	// GetHelmChart types the chart file application/gzip. The OCM spec requires the Helm chart
	// media type for a Helm tar archive, and Helm download handlers select on it. The media type
	// is not part of genericBlobDigest/v1, so the digest stays the same.
	chartFile := map[string]any{
		"type":      runtime.NewVersionedType(filev1alpha1.FileType, filev1alpha1.Version).String(),
		"uri":       fmt.Sprintf("${%s.output.chartFile.uri}", getResourceID),
		"mediaType": registry.ChartLayerMediaType,
	}
	addResourceTransform, err := uploadFileAsLocalResource(toSpec, val.Descriptor.Component.Name, val.Descriptor.Component.Version, addResourceID, getResourceID,
		chartFile, "", addLabel(&val.Descriptor.Component, resource.Name, "LocalBlob", toSpec))
	if err != nil {
		return fmt.Errorf("failed to create local resource upload transformation: %w", err)
	}
	tgd.Transformations = append(tgd.Transformations, addResourceTransform)
	resourceTransformIDs[i] = addResourceID
	return nil
}

// isExcludedFromSignature reports whether d is the marker that keeps the resource content out
// of the signature. Either field marks it, as in signing and in download verification.
func isExcludedFromSignature(d *v2.Digest) bool {
	return strings.EqualFold(d.HashAlgorithm, descriptor.NoDigest) || strings.EqualFold(d.NormalisationAlgorithm, descriptor.ExcludeFromSignature)
}

// processHelm fetches a Helm chart from an oci:// repository and converts it to an OCI
// artifact. With an empty ociImageReference the artifact is embedded as a local blob in the
// target; otherwise it is pushed as a separate OCI artifact to ociImageReference.
func processHelm(resource v2.Resource, id string, val *discoveryValue, tgd *transformv1alpha1.TransformationGraphDefinition, toSpec runtime.Typed, resourceTransformIDs map[int]string, i int, ociImageReference string) error {
	resourceIdentity := resource.ToIdentity()
	resourceID := identityToTransformationID(resourceIdentity)
	getResourceID := fmt.Sprintf("%sGet%s", id, resourceID)
	convertResourceID := fmt.Sprintf("%sConvert%s", id, resourceID)
	addResourceID := fmt.Sprintf("%sAdd%s", id, resourceID)

	if err := appendGetHelmChartTransform(tgd, resource, val, getResourceID); err != nil {
		return err
	}

	// convert chart to oci artifact transformation
	convertToOCITransform := transformv1alpha1.GenericTransformation{
		TransformationMeta: meta.TransformationMeta{
			Type:  helmv1alpha1.ConvertHelmToOCIV1alpha1,
			ID:    convertResourceID,
			Label: convertLabel(&val.Descriptor.Component, resource.Name),
		},
		Spec: &runtime.Unstructured{Data: map[string]any{
			"resource":  fmt.Sprintf("${%s.output.resource}", getResourceID),
			"chartFile": fmt.Sprintf("${%s.output.chartFile}", getResourceID),
			"provFile":  fmt.Sprintf("${%s.output.?provFile}", getResourceID),
		}},
	}
	tgd.Transformations = append(tgd.Transformations, convertToOCITransform)

	var addResourceTransform transformv1alpha1.GenericTransformation
	if ociImageReference != "" {
		addResourceTransform = ociAddArtifact(addResourceID, convertResourceID, ociImageReference, addLabel(&val.Descriptor.Component, resource.Name, "OCIArtifact", toSpec))
	} else {
		var err error
		if addResourceTransform, err = uploadAsLocalResource(toSpec, val.Descriptor.Component.Name, val.Descriptor.Component.Version, addResourceID, convertResourceID, fmt.Sprintf("${%s.output.resource.access.imageReference}", convertResourceID), addLabel(&val.Descriptor.Component, resource.Name, "LocalBlob", toSpec)); err != nil {
			return fmt.Errorf("failed to create oci upload as local resource transformation: %w", err)
		}
	}

	tgd.Transformations = append(tgd.Transformations, addResourceTransform)

	// Track this resource's transformation
	resourceTransformIDs[i] = addResourceID

	return nil
}
