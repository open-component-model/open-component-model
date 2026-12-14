package internal

// Media types of a Helm chart stored as an OCI artifact.
// See https://helm.sh/docs/topics/registries/#helm-chart-manifest
const (
	// ConfigMediaType is the media type of the config of a chart artifact.
	ConfigMediaType = "application/vnd.cncf.helm.config.v1+json"
	// ChartLayerMediaType is the media type of the layer holding the packaged chart.
	ChartLayerMediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	// ProvLayerMediaType is the media type of the layer holding the provenance file.
	ProvLayerMediaType = "application/vnd.cncf.helm.chart.provenance.v1.prov"
	// LegacyChartLayerMediaType is the media type Helm used for the chart layer before 3.7.
	LegacyChartLayerMediaType = "application/tar+gzip"
)
