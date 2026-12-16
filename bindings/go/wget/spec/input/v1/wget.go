package v1

import (
	"errors"
	"fmt"
	"net/url"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	Type = "Wget"
)

// Wget (aka "HTTP") describes an input sourced by downloading a resource from an HTTP/S URL
// during component construction. The downloaded content is stored as a local blob
// in the component version.
//
// Verification against a source-side checksum is a deployment concern, not a
// descriptor concern: configure it with `checksum.http.config.ocm.software/v1alpha1`
// (see `bindings/go/configuration/checksum/http/v1alpha1/spec`), which steers
// both this input method and the wget access-type digest processor.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Wget struct {
	// +ocm:jsonschema-gen:enum=wget/v1,Wget/v1,HTTP/v1,http/v1
	// +ocm:jsonschema-gen:enum:deprecated=wget,Wget,HTTP,http
	Type runtime.Type `json:"type"`

	// URL is the HTTP or HTTPS endpoint to download the resource from.
	// Other URL schemes are rejected.
	URL string `json:"url,case:ignore"` // case:ignore still decodes the legacy upper-case "URL" member OCM v1 wrote.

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

func (t *Wget) String() string {
	return t.URL
}

// Validate verifies that the URL of the Wget input is set and uses a supported scheme.
func (t *Wget) Validate() error {
	if t.URL == "" {
		return errors.New("url is required")
	}
	parsed, err := url.Parse(t.URL)
	if err != nil {
		// The parse error quotes the URL, which may carry credentials or a
		// presigned query; report only the reason.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("invalid url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("url must use the http or https scheme, got %q", parsed.Scheme)
	}
	return nil
}
