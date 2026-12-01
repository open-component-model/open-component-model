package transformers

import (
	extractv1 "ocm.software/open-component-model/bindings/go/configuration/extract/v1/spec"
)

const (
	HELMTransformer = "helm"

	// ChartLayerMediaType is the reserved media type for Helm chart package content
	ChartLayerMediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

	// ProvLayerMediaType is the reserved media type for Helm chart provenance files
	ProvLayerMediaType = "application/vnd.cncf.helm.chart.provenance.v1.prov"

	// LegacyChartLayerMediaType is the legacy reserved media type for Helm chart package content.
	LegacyChartLayerMediaType = "application/tar+gzip"
)

var HELMTransformerConfig = extractv1.Config{
	Rules: []extractv1.Rule{
		{
			LayerSelectors: []*extractv1.LayerSelector{
				{
					MatchExpressions: []extractv1.LayerSelectorRequirement{
						{
							Key:      extractv1.LayerMediaTypeKey,
							Operator: extractv1.LayerSelectorOpIn,
							Values: []string{
								ChartLayerMediaType,
								LegacyChartLayerMediaType,
							},
						},
					},
				},
			},
		},
		{
			LayerSelectors: []*extractv1.LayerSelector{
				{
					MatchExpressions: []extractv1.LayerSelectorRequirement{
						{
							Key:      extractv1.LayerMediaTypeKey,
							Operator: extractv1.LayerSelectorOpIn,
							Values: []string{
								ProvLayerMediaType,
							},
						},
					},
				},
			},
		},
	},
}

func init() {
	defaultTransformers[HELMTransformer] = &HELMTransformerConfig
}
