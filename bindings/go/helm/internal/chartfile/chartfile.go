// Package chartfile loads Helm charts from a directory or a packaged chart (.tgz) and
// packages chart directories.
//
// It stays off Helm's own chart model (helm.sh/helm/v4/pkg/chart/v2 and everything
// importing it, such as the loader, getter, downloader, repo and registry packages):
// that model reads its default capabilities from the client-go scheme at package
// initialisation, which links all of k8s.io/api and client-go into every importing
// binary. Instead the Kubernetes-free parts of Helm's chart model, loader and archiver
// are used through the chartmodel package, so that loading validates a chart exactly as
// Helm does and packaging produces the same archive bytes as `helm package`.
package chartfile

import (
	"io"

	"ocm.software/open-component-model/bindings/go/helm/internal/chartmodel"
)

// Name is the name of the file describing a chart, in the root of the chart.
const Name = chartmodel.ChartfileName

// Load reads and validates the chart at path, which is a chart directory or a packaged
// chart (.tgz). Everything Helm rejects is rejected here as well: a broken Chart.yaml,
// values.yaml, Chart.lock or values.schema.json, an invalid name, version, chart type,
// maintainer or dependency, and archives whose paths leave the chart or exceed Helm's
// size limit — recursively, for the subcharts in charts/ too.
func Load(path string) (*chartmodel.Chart, error) {
	return chartmodel.Load(path)
}

// LoadArchive reads and validates the packaged chart (.tgz) in r.
func LoadArchive(r io.Reader) (*chartmodel.Chart, error) {
	return chartmodel.LoadArchive(r)
}

// Package archives the loaded chart as <name>-<version>.tgz in outDir and returns the
// path of the archive. The bytes are those `helm package` writes for the same chart.
func Package(chart *chartmodel.Chart, outDir string) (string, error) {
	return chartmodel.Save(chart, outDir)
}
