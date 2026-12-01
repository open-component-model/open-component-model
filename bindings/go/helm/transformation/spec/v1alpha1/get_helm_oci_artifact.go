package v1alpha1

import (
	"ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const GetHelmChartOCIArtifactType = "GetHelmChartOCIArtifact"

// GetHelmChartOCIArtifact is a transformer specification to copy a Helm chart from an
// oci:// Helm repository into an OCI layout, byte for byte. Unlike GetHelmChart followed by
// ConvertHelmToOCI, it does not repack the chart, so the manifest digest stays the one the
// registry serves. Credentials are resolved for the Helm repository of the resource.
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type GetHelmChartOCIArtifact struct {
	// +ocm:jsonschema-gen:enum=GetHelmChartOCIArtifact/v1alpha1
	Type   runtime.Type                   `json:"type"`
	ID     string                         `json:"id"`
	Spec   *GetHelmChartOCIArtifactSpec   `json:"spec"`
	Output *GetHelmChartOCIArtifactOutput `json:"output,omitzero"`
}

// GetHelmChartOCIArtifactOutput is the output specification of the GetHelmChartOCIArtifact
// transformation.
// +k8s:deepcopy-gen=true
// +ocm:jsonschema-gen=true
type GetHelmChartOCIArtifactOutput struct {
	// File is the file access specification for the OCI layout of the chart, tagged with
	// the chart version.
	File v1alpha1.File `json:"file"`
	// Resource is the resource descriptor with an OCI image access and the manifest digest.
	Resource *v2.Resource `json:"resource"`
}

// GetHelmChartOCIArtifactSpec is the input specification for the GetHelmChartOCIArtifact
// transformation.
// +k8s:deepcopy-gen=true
// +ocm:jsonschema-gen=true
type GetHelmChartOCIArtifactSpec struct {
	// Resource is the resource descriptor with a helm access to an oci:// Helm repository.
	Resource *v2.Resource `json:"resource"`
	// OutputPath is the path where the OCI layout should be written to.
	// If empty, a temporary file will be created.
	OutputPath string `json:"outputPath,omitempty"`
}
