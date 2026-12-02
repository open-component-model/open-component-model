package v1

import (
	"fmt"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// BlackDuckIdentityType is the consumer identity type of the API token the Black Duck
// scanner presents to a Black Duck server.
const BlackDuckIdentityType = "BlackDuck"

var (
	// BlackDuckType is the unversioned consumer identity type: what the credential
	// graph is asked with.
	BlackDuckType = runtime.NewUnversionedType(BlackDuckIdentityType)
	// BlackDuckVersionedType is the versioned consumer identity type: what
	// configuration should spell.
	BlackDuckVersionedType = runtime.NewVersionedType(BlackDuckIdentityType, Version)
)

// CredentialAPIToken is the property of the credentials (Credentials/v1) a BlackDuck
// identity is resolved to: the API token of the Black Duck user the scanner acts as.
const CredentialAPIToken = "apiToken"

// BlackDuckIdentity is the typed consumer identity of the API token for a Black Duck
// server. It is derived from the URL of the server.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type BlackDuckIdentity struct {
	// +ocm:jsonschema-gen:enum=BlackDuck/v1
	// +ocm:jsonschema-gen:enum:deprecated=BlackDuck
	Type runtime.Type `json:"type"`
	// Scheme is the scheme of the URL of the server.
	Scheme string `json:"scheme,omitempty"`
	// Hostname is the host name of the URL of the server.
	Hostname string `json:"hostname,omitempty"`
	// Port is the port of the URL of the server.
	Port string `json:"port,omitempty"`
	// Path is the path of the URL of the server without its leading slash.
	Path string `json:"path,omitempty"`
}

// BlackDuck returns the consumer identity of the API token for the Black Duck server
// at the given URL: its scheme, host name, port and path. The token is the property
// [CredentialAPIToken] of the credentials the identity is resolved to.
func BlackDuck(server string) (runtime.Identity, error) {
	identity, err := urlIdentity(server)
	if err != nil {
		return nil, fmt.Errorf("url %q: %w", server, err)
	}
	identity.SetType(BlackDuckType)
	return identity, nil
}
