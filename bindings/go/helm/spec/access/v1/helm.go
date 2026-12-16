package v1

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	Type              = "Helm"
	LegacyType        = "helm"
	LegacyTypeVersion = "v1"
)

// Helm describes the access for a helm chart hosted in a classic HTTP/HTTPS
// Helm repository.
// This spec is aligned with ocm v1 https://github.com/open-component-model/ocm/blob/main/api/ocm/extensions/accessmethods/helm/method.go#L41
//
// TLS credentials (CA certificates, client certificates, private keys) should be
// provided through the credential resolver.
//
// Charts in OCI registries (oci:// scheme) are read as well, with the
// OCIRegistry credential identity of the chart repository, but the OCI access
// type is recommended for them.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Helm struct {
	// +ocm:jsonschema-gen:enum=Helm/v1,helm/v1
	// +ocm:jsonschema-gen:enum:deprecated=Helm,helm
	Type runtime.Type `json:"type"`

	// HelmRepository is the URL of the helm repository to load the chart from.
	HelmRepository string `json:"helmRepository"`

	// HelmChart is the name of the helm chart, optionally followed by a colon and its
	// version (for example mariadb:12.2.7).
	HelmChart string `json:"helmChart"`

	// Version can either be specified as part of the chart name or separately. It must name a
	// version that the repository index lists verbatim; SemVer constraints ("1.x", "^1.0.0")
	// are not resolved. A leading "v" is optional, as SemVer does not treat it as part of the
	// version. An omitted version resolves to the newest version in the index at the time the
	// resource is digested, and is pinned into the access from then on.
	Version string `json:"version,omitempty"`
}

// Validate verifies that the required fields of the Helm access are set and that the helm
// repository is a well formed URL.
func (h *Helm) Validate() error {
	if h.HelmRepository == "" {
		return errors.New("helmRepository is required")
	}
	if h.HelmChart == "" {
		return errors.New("helmChart is required")
	}
	if _, err := url.Parse(h.HelmRepository); err != nil {
		return fmt.Errorf("invalid helmRepository: %w", parseReason(err))
	}
	return nil
}

func (h *Helm) ChartReference() (string, error) {
	repo := h.HelmRepository
	chartName := h.GetChartName()
	version := h.GetVersion()

	if chartName == "" {
		return "", fmt.Errorf("chart name is required to construct chart reference")
	}

	u, err := url.Parse(repo)
	if err != nil {
		return "", fmt.Errorf("error parsing helm repository URL: %w", parseReason(err))
	}
	u.Path, err = url.JoinPath(u.Path, chartName) //nolint:gosec // G125: chartName is a path relative to the helm repository by design; ChartReference tests pin the resolution
	if err != nil {
		return "", fmt.Errorf("error joining chart name to helm repository URL: %w", parseReason(err))
	}
	ref := u.String()
	if version != "" {
		ref += ":" + version
	}
	return ref, nil
}

// OCIReference returns the OCI image reference of a chart in an oci:// repository: the
// ChartReference without the scheme. An OCI tag cannot hold "+", so helm pushes a version
// with build metadata (1.0.0+build) under a tag with "_" in its place (1.0.0_build), and
// this does the same.
func (h *Helm) OCIReference() (string, error) {
	ref, err := h.ChartReference()
	if err != nil {
		return "", err
	}
	if version := h.GetVersion(); version != "" {
		ref = strings.TrimSuffix(ref, version) + strings.ReplaceAll(version, "+", "_")
	}
	return strings.TrimPrefix(ref, "oci://"), nil
}

func (h *Helm) GetChartName() string {
	chartParts := strings.Split(h.HelmChart, ":")
	return chartParts[0]
}

func (h *Helm) GetVersion() string {
	if h.Version != "" {
		return h.Version
	}

	// If version is not specified separately, try to parse it from the chart name.
	chartParts := strings.Split(h.HelmChart, ":")
	if len(chartParts) == 2 {
		return chartParts[1]
	}

	return ""
}

// parseReason drops the URL from a url.Parse error: it may carry credentials or a
// presigned query.
func parseReason(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}
