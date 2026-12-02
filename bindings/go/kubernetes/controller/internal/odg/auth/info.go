package auth

import (
	"net/http"
	"net/url"
	"slices"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// identifierOIDC is the type of the identifier of a user of an OIDC provider.
const identifierOIDC = "oidc"

// UserInfo is what [PathUser] answers: who the caller is and what it may do. The
// members are the ones the Python service answered with; Bindings is added.
type UserInfo struct {
	// ID names the caller as the history does ([Principal.Actor]): the id of the
	// stored user, "<issuer>#<subject>" for a machine client whose token was verified
	// without a login, "anonymous" for the administrator of a service without
	// authentication.
	ID string `json:"id"`
	// Identifiers always holds one entry.
	Identifiers []UserIdentifier `json:"identifiers"`
	// Roles are the roles the caller holds, for whichever tenants.
	Roles []Role `json:"roles"`
	// Permissions are the permissions of those roles.
	Permissions []Permission `json:"permissions"`
	// Bindings say for which tenants each role is held.
	Bindings []store.RoleGrant `json:"bindings"`
}

// UserIdentifier names a user at an identity provider.
type UserIdentifier struct {
	// Type is "oidc".
	Type       string       `json:"type"`
	Identifier UserIdentity `json:"identifier"`
}

// UserIdentity is how an OIDC provider knows a user. Username, EmailAddress and
// Hostname are what the dashboard shows; Sub and Issuer are the identity itself.
type UserIdentity struct {
	// Username is the name of the user, else the e-mail address, else the subject.
	Username     string `json:"username"`
	EmailAddress string `json:"email_address,omitempty"`
	// Hostname is the host of the issuer.
	Hostname string `json:"hostname"`
	Sub      string `json:"sub"`
	Issuer   string `json:"issuer"`
}

// RBAC is what [PathRBAC] answers: the roles and the permissions there are.
type RBAC struct {
	Permissions []Permission `json:"permissions"`
	Roles       []Role       `json:"roles"`
}

// OpenIDConfiguration is what [PathOpenIDConfiguration] answers: the service as the
// issuer of its session tokens, for anybody who wants to verify one.
type OpenIDConfiguration struct {
	Issuer                           string   `json:"issuer"`
	JWKSURI                          string   `json:"jwks_uri"`
	ResponseTypesSupported           []string `json:"response_types_supported"`
	SubjectTypesSupported            []string `json:"subject_types_supported"`
	IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
}

// user describes the caller. The route is not public: the middleware has put the
// principal into the context of the request.
func (s *Service) user(w http.ResponseWriter, r *http.Request) {
	principal, ok := PrincipalFrom(r.Context())
	if !ok {
		s.unauthenticated(w, r, errNoCredentials)
		return
	}
	writeJSON(w, http.StatusOK, describe(principal))
}

// describe returns what is said about a principal.
func describe(principal Principal) UserInfo {
	names := roleNames(principal.Bindings)
	info := UserInfo{
		ID:          principal.Actor(),
		Roles:       []Role{},
		Permissions: []Permission{},
		Bindings:    principal.Grants(),
	}
	identifier := UserIdentity{Username: principal.DisplayName, EmailAddress: principal.Email, Sub: principal.Subject, Issuer: principal.Issuer}
	if identifier.Username == "" {
		identifier.Username = principal.Email
	}
	if identifier.Username == "" {
		identifier.Username = principal.Subject
	}
	if issuer, err := url.Parse(principal.Issuer); err == nil {
		identifier.Hostname = issuer.Hostname()
	}
	info.Identifiers = []UserIdentifier{{Type: identifierOIDC, Identifier: identifier}}
	for _, role := range Roles() {
		if slices.Contains(names, role.Name) {
			info.Roles = append(info.Roles, role)
		}
	}
	for _, held := range builtin.permissionsOf(names) {
		info.Permissions = append(info.Permissions, Permission{
			Name: held.Name, Routes: slices.Clone(held.Routes), Methods: slices.Clone(held.Methods),
		})
	}
	return info
}

// rbac lists the roles and permissions there are.
func (s *Service) rbac(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, RBAC{Permissions: Permissions(), Roles: Roles()})
}

// openIDConfiguration describes the service as the issuer of its session tokens.
func (s *Service) openIDConfiguration(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, OpenIDConfiguration{
		Issuer:                           s.site.base,
		JWKSURI:                          s.site.base + PathJWKS,
		ResponseTypesSupported:           []string{"id_token"},
		SubjectTypesSupported:            []string{"public"},
		IDTokenSigningAlgValuesSupported: []string{sessionAlgorithm},
	})
}

// jwks serves the public halves of the session keys. A service without authentication
// issues no tokens and has no keys.
func (s *Service) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.keys.jwks())
}
