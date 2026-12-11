package internal

import (
	"fmt"
	"strings"

	godigest "github.com/opencontainers/go-digest"

	filev1alpha1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmv1alpha1 "ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1/meta"
)

// processHelmTgz copies an HTTP(S) chart as its tgz, byte for byte. Converting it to an OCI
// artifact would replace its genericBlobDigest/v1 digest and break a signature.
func processHelmTgz(resource v2.Resource, id string, val *discoveryValue, tgd *transformv1alpha1.TransformationGraphDefinition, toSpec runtime.Typed, resourceTransformIDs map[int]string, i int) error {
	resourceIdentity := resource.ToIdentity()
	if err := checkHelmTgzDigest(resource.Digest); err != nil {
		return fmt.Errorf("helm chart %s is copied as a tgz local blob, but %w", resourceIdentity, err)
	}
	resourceID := identityToTransformationID(resourceIdentity)
	getResourceID := fmt.Sprintf("%sGet%s", id, resourceID)
	addResourceID := fmt.Sprintf("%sAdd%s", id, resourceID)

	unstructured, err := runtime.UnstructuredFromMixedData(map[string]any{
		"resource": resource,
	})
	if err != nil {
		return fmt.Errorf("cannot create unstructured spec for GetHelmChartV1alpha1 transformation: %w", err)
	}

	getChartTransform := transformv1alpha1.GenericTransformation{
		TransformationMeta: meta.TransformationMeta{
			Type:  helmv1alpha1.GetHelmChartV1alpha1,
			ID:    getResourceID,
			Label: getLabel(&val.Descriptor.Component, resource.Name),
		},
		Spec: unstructured,
	}
	tgd.Transformations = append(tgd.Transformations, getChartTransform)

	addResourceTransform, err := uploadAsLocalResource(toSpec, val.Descriptor.Component.Name, val.Descriptor.Component.Version, addResourceID, getResourceID,
		"", addLabel(&val.Descriptor.Component, resource.Name, "LocalBlob", toSpec))
	if err != nil {
		return fmt.Errorf("failed to create local resource upload transformation: %w", err)
	}
	// GetHelmChart types the chart application/gzip, but the OCM spec and the Helm download
	// handlers need the Helm chart media type. The media type is not part of the digest.
	addResourceTransform.Spec.Data["file"] = map[string]any{
		"type":      runtime.NewVersionedType(filev1alpha1.FileType, filev1alpha1.Version).String(),
		"uri":       fmt.Sprintf("${%s.output.chartFile.uri}", getResourceID),
		"mediaType": helmChartLayerMediaType,
	}
	tgd.Transformations = append(tgd.Transformations, addResourceTransform)

	resourceTransformIDs[i] = addResourceID

	return nil
}

const hashAlgorithmSHA256 = "SHA-256"

// checkHelmTgzDigest is stricter than download verification: the local blob store accepts
// only "SHA-256" and compares the value as a raw string. The digest is signed, so it is not
// rewritten to fit.
func checkHelmTgzDigest(d *v2.Digest) error {
	if d == nil {
		return nil
	}
	// Only the full exclude-from-signature marker skips the check: the local blob store
	// fails on most partial markers after the download.
	if strings.EqualFold(d.HashAlgorithm, descriptor.NoDigest) &&
		strings.EqualFold(d.NormalisationAlgorithm, descriptor.ExcludeFromSignature) &&
		strings.EqualFold(d.Value, descriptor.NoDigest) {
		return nil
	}
	if n := d.NormalisationAlgorithm; n != "" && n != descriptor.GenericBlobDigestV1 {
		return fmt.Errorf("its digest uses normalisation %q instead of %q", n, descriptor.GenericBlobDigestV1)
	}
	if h := d.HashAlgorithm; h != "" && h != hashAlgorithmSHA256 {
		return fmt.Errorf("its digest uses hash algorithm %q instead of %s", h, hashAlgorithmSHA256)
	}
	if v := d.Value; v != "" && godigest.SHA256.Validate(v) != nil {
		return fmt.Errorf("its digest value %q is not bare lowercase SHA-256 hex", v)
	}
	return nil
}

// helmOCIArtifactResource points resource at the original OCI artifact of an oci:// chart
// and returns it with its OCI access.
// An ociArtifactDigest/v1 digest pins the copy to that manifest, even if the tag moved.
// A genericBlobDigest/v1 digest is checked on the source and kept on the target: OCM v2 before
// v0.22.0 stores the manifest digest there, which keeps a signature valid. OCM v1 stores the
// chart layer digest; only the transfer step knows the manifest and replaces that digest with
// the ociArtifactDigest/v1 of the manifest, which breaks a signature over it.
func helmOCIArtifactResource(resource v2.Resource, access *helmv1.Helm) (v2.Resource, *ociv1.OCIImage, error) {
	ref, err := access.OCIReference()
	if err != nil {
		return v2.Resource{}, nil, fmt.Errorf("cannot build chart reference: %w", err)
	}
	if d := resource.Digest; d != nil && d.NormalisationAlgorithm == descriptor.OCIArtifactDigestV1 {
		pin, err := integrity.ParseDigest(descriptor.ConvertFromV2Digest(d))
		if err != nil {
			return v2.Resource{}, nil, fmt.Errorf("cannot pin chart %s to its manifest digest: %w", ref, err)
		}
		if pin != "" {
			ref += "@" + pin.String()
		}
	}
	ociAccess := &ociv1.OCIImage{
		Type:           runtime.NewVersionedType(ociv1.LegacyType, ociv1.LegacyTypeVersion),
		ImageReference: ref,
	}
	raw := &runtime.Raw{}
	if err := scheme.Convert(ociAccess, raw); err != nil {
		return v2.Resource{}, nil, fmt.Errorf("cannot convert OCI access of chart %s: %w", ref, err)
	}
	resource = *resource.DeepCopy()
	resource.Access = raw
	return resource, ociAccess, nil
}

// helmChartLayerMediaType is the media type of a Helm chart archive, as Helm declares it for
// the chart layer of an OCI artifact. It is not imported from Helm, whose registry package links
// the Kubernetes client stack into the ocm CLI.
const helmChartLayerMediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

// isOCIHelmRepository reports whether helmRepository is an OCI registry (oci://).
func isOCIHelmRepository(helmRepository string) bool {
	return strings.HasPrefix(helmRepository, "oci://")
}
