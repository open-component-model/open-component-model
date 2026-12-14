package download

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"sigs.k8s.io/yaml"
)

// maxReportedVersions bounds the version list in the error of [ChartVersionFromIndex]: a public
// repository index carries hundreds of versions per chart, and the error ends up in CLI output
// and in controller conditions. The index is sorted newest-first, so the listed ones are the
// newest; the count of the remaining ones is reported alongside.
const maxReportedVersions = 10

// Index is the part of the index.yaml of a Helm repository that locating a chart needs.
// See https://helm.sh/docs/topics/chart_repository/#the-index-file
type Index struct {
	APIVersion string `json:"apiVersion"`
	// Entries lists the versions of each chart by chart name, newest first.
	Entries map[string][]*ChartVersion `json:"entries"`
}

// ChartVersion is one version of a chart in an [Index].
type ChartVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// URLs are the locations of the packaged chart, absolute or relative to the repository.
	URLs []string `json:"urls"`
	// Digest is the SHA-256 of the packaged chart, if the repository states one.
	Digest string `json:"digest,omitempty"`
}

// ParseIndex parses the index.yaml of a Helm repository, which some repositories serve as JSON.
func ParseIndex(data []byte) (*Index, error) {
	if len(data) == 0 {
		return nil, errors.New("empty index.yaml file")
	}
	index := &Index{}
	// JSON is YAML as well, but the YAML parser takes far longer for the large indexes.
	if err := json.Unmarshal(data, index); err != nil {
		index = &Index{}
		if err := yaml.Unmarshal(data, index); err != nil {
			return nil, err
		}
	}
	if index.APIVersion == "" {
		return nil, errors.New("no API version specified")
	}
	index.sort()
	return index, nil
}

// sort orders the versions of every chart newest first. Versions that are not SemVer go last.
func (i *Index) sort() {
	for _, versions := range i.Entries {
		parsed := make(map[*ChartVersion]*semver.Version, len(versions))
		for _, cv := range versions {
			if cv == nil {
				continue
			}
			if v, err := semver.NewVersion(cv.Version); err == nil {
				parsed[cv] = v
			}
		}
		slices.SortStableFunc(versions, func(a, b *ChartVersion) int {
			va, vb := parsed[a], parsed[b]
			switch {
			case va == nil && vb == nil:
				return 0
			case va == nil:
				return 1
			case vb == nil:
				return -1
			}
			return vb.Compare(va)
		})
	}
}

// ChartVersionFromIndex looks a chart version up in a Helm repository index.
//
// A requested version must name exactly one index entry. Helm itself interprets the
// version as a SemVer *constraint* and falls back to the closest version it matches
// ("1.x" or "^1.0.0" select the newest 1.y.z), which would silently bind a resource to a
// chart that was never requested.
//
// The only tolerated difference is a leading "v", which SemVer does not consider part of
// the version: "v1.2.3" resolves the index entry "1.2.3" and vice versa, as helm itself
// and OCM v1 did. An exact match always wins over a prefix-normalised one, so an index
// carrying both spellings stays unambiguous.
//
// An empty version selects the newest release in the index, skipping pre-releases, which is
// helm's behaviour for an unversioned chart reference. Callers that persist the result (digest
// processing) must pin the resolved version so that a later download resolves the same chart.
func ChartVersionFromIndex(index *Index, chartName, version string) (*ChartVersion, error) {
	versions, ok := index.Entries[chartName]
	if !ok || len(versions) == 0 {
		return nil, fmt.Errorf("chart %q not found in repository index", chartName)
	}

	if version == "" {
		for _, cv := range versions {
			if cv == nil {
				continue
			}
			if v, err := semver.NewVersion(cv.Version); err == nil && v.Prerelease() == "" {
				return cv, nil
			}
		}
		return nil, fmt.Errorf("no version of chart %q found in repository index", chartName)
	}

	var prefixMatch *ChartVersion
	unprefixed := strings.TrimPrefix(version, "v")
	for _, cv := range versions {
		if cv == nil || cv.Version == "" {
			continue
		}
		if cv.Version == version {
			return cv, nil
		}
		if prefixMatch == nil && strings.TrimPrefix(cv.Version, "v") == unprefixed {
			prefixMatch = cv
		}
	}
	if prefixMatch != nil {
		return prefixMatch, nil
	}

	return nil, fmt.Errorf("chart %q version %q not found in repository index (available: %s)",
		chartName, version, availableVersions(versions))
}

// availableVersions lists the newest versions of the chart, plus how many were elided.
func availableVersions(versions []*ChartVersion) string {
	listed := make([]string, 0, min(len(versions), maxReportedVersions))
	elided := 0
	for _, cv := range versions {
		if cv == nil || cv.Version == "" {
			continue
		}
		if len(listed) == maxReportedVersions {
			elided++
			continue
		}
		listed = append(listed, cv.Version)
	}
	switch {
	case len(listed) == 0:
		return "none"
	case elided > 0:
		return fmt.Sprintf("%s and %d more", strings.Join(listed, ", "), elided)
	default:
		return strings.Join(listed, ", ")
	}
}
