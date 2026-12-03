package v1

import (
	"fmt"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// BDBAIdentityType is the consumer identity type of the API token the BDBA scanner
// presents to a BDBA server (Black Duck Binary Analysis).
const BDBAIdentityType = "BDBA"

var (
	// BDBAType is the unversioned consumer identity type: what the credential graph is
	// asked with.
	BDBAType = runtime.NewUnversionedType(BDBAIdentityType)
	// BDBAVersionedType is the versioned consumer identity type: what configuration
	// should spell.
	BDBAVersionedType = runtime.NewVersionedType(BDBAIdentityType, Version)
)

// BDBAIdentity is the typed consumer identity of the API token for a BDBA server. It is
// derived from the URL of the server; the token is the property [CredentialAPIToken] of
// the credentials (Credentials/v1) the identity is resolved to.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type BDBAIdentity struct {
	// +ocm:jsonschema-gen:enum=BDBA/v1
	// +ocm:jsonschema-gen:enum:deprecated=BDBA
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

// BDBA returns the consumer identity of the API token for the BDBA server at the given
// URL: its scheme, host name, port and path. The token is the property
// [CredentialAPIToken] of the credentials the identity is resolved to.
func BDBA(server string) (runtime.Identity, error) {
	identity, err := urlIdentity(server)
	if err != nil {
		return nil, fmt.Errorf("url %q: %w", server, err)
	}
	identity.SetType(BDBAType)
	return identity, nil
}
