package v1

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	Type              = "Helm"
	LegacyType        = "helm"
	LegacyTypeVersion = "v1"

	// LabelOCICreated is the resource label that holds the creation date written into the
	// OCI manifest of a chart from an HTTP(S) repository. The manifest digest depends on
	// that date, so the label lets a later conversion rebuild the manifest with the digest
	// recorded for the resource. The value is a JSON string in RFC 3339, UTC, to the second.
	// Whoever records the digest sets signing: true on the label.
	LabelOCICreated = "helm.ocm.software/oci-created"
)

// ParseOCICreated reads the value of the LabelOCICreated label.
// Only the RFC 3339 form in UTC to the second is accepted: any other spelling of the same
// instant would give another manifest annotation and so another manifest digest.
// It lives next to the label so that a transfer can check the label before it copies.
func ParseOCICreated(value jsontext.Value) (time.Time, error) {
	var text string
	if err := json.Unmarshal(value, &text); err != nil {
		return time.Time{}, fmt.Errorf("label %s must be a JSON string: %w", LabelOCICreated, err)
	}
	created, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, fmt.Errorf("label %s must be an RFC 3339 date: %w", LabelOCICreated, err)
	}
	created = created.UTC()
	if created.Format(time.RFC3339) != text {
		return time.Time{}, fmt.Errorf("label %s must be an RFC 3339 date in UTC to the second, got %q", LabelOCICreated, text)
	}
	return created, nil
}

// Helm describes the access for a helm chart hosted in a classic HTTP/HTTPS
// Helm repository.
// This spec is aligned with ocm v1 https://github.com/open-component-model/ocm/blob/main/api/ocm/extensions/accessmethods/helm/method.go#L41
//
// TLS credentials (CA certificates, client certificates, private keys) should be
// provided through the credential resolver.
//
// For Helm charts stored in OCI registries (oci:// scheme), use the OCI access
// type instead.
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
		return fmt.Errorf("invalid helmRepository %q: %w", h.HelmRepository, err)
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
		return "", fmt.Errorf("error parsing helm repository URL: %w", err)
	}
	u.Path, err = url.JoinPath(u.Path, chartName)
	if err != nil {
		return "", fmt.Errorf("error joining chart name to helm repository URL: %w", err)
	}
	ref := u.String()
	if version != "" {
		ref += ":" + version
	}
	return ref, nil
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
