package v1

import (
	"errors"
	"fmt"
	"net/url"

	"ocm.software/open-component-model/bindings/go/http/redact"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Wget (aka "HTTP") describes the access for an HTTP-downloadable resource.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Wget struct {
	// +ocm:jsonschema-gen:enum=Wget/v1,wget/v1,HTTP/v1,http/v1
	// +ocm:jsonschema-gen:enum:deprecated=Wget,wget,HTTP,http
	Type runtime.Type `json:"type"`

	// URL is the HTTP or HTTPS endpoint to download the resource from.
	// Other URL schemes are rejected.
	URL redact.SecretURL `json:"url,case:ignore"` // case:ignore still decodes the legacy upper-case "URL" member OCM v1 wrote.

	// MediaType is the media type of the resource with optional format qualifiers.
	// If empty, the Content-Type response header is used, falling back to
	// application/octet-stream.
	MediaType string `json:"mediaType,omitempty"`

	// Header contains HTTP headers to be sent with the request.
	Header map[string][]string `json:"header,omitempty"`

	// Verb is the HTTP method to use (GET, POST, etc.). Defaults to GET.
	Verb string `json:"verb,omitempty"`

	// Body is the HTTP body to send with the request, base64-encoded in JSON and YAML.
	Body []byte `json:"body,omitempty"`

	// NoRedirect disables following HTTP redirects when set to true.
	NoRedirect bool `json:"noRedirect,omitzero"`
}

// Validate verifies that the URL of the Wget access is set and uses a supported scheme.
func (t *Wget) Validate() error {
	if t.URL == "" {
		return errors.New("url is required")
	}
	parsed, err := url.Parse(string(t.URL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", redact.Error(err))
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("url must use the http or https scheme, got %q", parsed.Scheme)
	}
	return nil
}
