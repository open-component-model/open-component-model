package credentials

import (
	"net/http"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"

	v1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
)

// AuthClient builds an ORAS auth client for a registry from the shared HTTP
// client, the consumer identity and the credentials. It keeps the distribution
// spec token flow for basic credentials instead of attempting OAuth2 first,
// which not all registries implement. userAgent is added to every request
// made through the client, including token requests.
//
// Credentials bound to a port are only sent to that port; a portless identity
// matches the hostname on any port.
//
// OCI clients that resolve against an OCIRegistryIdentity should use it so
// they share the same token flow.
func AuthClient(httpClient *http.Client, identity *identityv1.OCIRegistryIdentity, credentials *v1.OCICredentials, userAgent string) *auth.Client {
	header := http.Header{"User-Agent": {userAgent}}
	return &auth.Client{
		Client:         httpClient,
		Cache:          auth.NewCache(),
		CredentialFunc: CredentialFunc(identity, credentials),
		Header:         header,
		TokenFetcher:   auth.NewCompositeTokenFetcher(httpClient, header, "", true),
	}
}
