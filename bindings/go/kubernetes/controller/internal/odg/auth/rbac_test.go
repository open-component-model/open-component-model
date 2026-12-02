package auth_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// The roles, for short.
const (
	reader  = odgv1alpha1.AccessReader
	writer  = odgv1alpha1.AccessWriter
	admin   = odgv1alpha1.AccessAdmin
	scanner = odgv1alpha1.AccessScanner
)

// parameter is a path parameter of the contract.
var parameter = regexp.MustCompile(`\{[^}]+\}`)

// TestAuthRBACAgreesWithTheAPIContract derives, for every operation of the contract of
// /api/v2, the roles the built-in permissions let call it, and compares them with the
// roles the contract names (x-odg-roles). The two are written independently: a route
// the table permits for a role the contract does not name, or the other way round, is
// a hole or a promise that is not kept.
func TestAuthRBACAgreesWithTheAPIContract(t *testing.T) {
	converted, err := yaml.YAMLToJSON(odgv2.Spec)
	require.NoError(t, err)
	var document struct {
		// A path has its operations by method, and members that are no operation
		// (its parameters).
		Paths map[string]map[string]jsontext.Value `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(converted, &document))

	operations := 0
	for path, members := range document.Paths {
		for method, member := range members {
			if !slices.Contains([]string{"get", "put", "post", "patch", "delete", "head", "options"}, method) {
				continue
			}
			var operation struct {
				OperationID string   `json:"operationId"`
				Roles       []string `json:"x-odg-roles"`
			}
			require.NoError(t, json.Unmarshal(member, &operation))
			require.NotEmpty(t, operation.OperationID)
			operations++
			t.Run(operation.OperationID, func(t *testing.T) {
				require.NotEmpty(t, operation.Roles, "the contract says who may call the operation")
				want := slices.Clone(operation.Roles)
				slices.Sort(want)
				// A path parameter may hold anything, also what looks like more path.
				for _, value := range []string{"x", "a.b-c", "with/slash", "42"} {
					concrete := parameter.ReplaceAllString(path, value)
					got := auth.PermittingRoles(strings.ToUpper(method), concrete)
					slices.Sort(got)
					assert.Equalf(t, want, got, "%s %s", strings.ToUpper(method), concrete)
					for _, role := range odgv1alpha1.AccessRoles() {
						assert.Equalf(t, slices.Contains(want, role), auth.Permitted([]string{role}, strings.ToUpper(method), concrete),
							"%s on %s %s", role, strings.ToUpper(method), concrete)
					}
				}
			})
		}
	}
	require.Equal(t, 27, operations, "every operation of the contract was compared")
}

func TestAuthRBACTable(t *testing.T) {
	for _, tt := range []struct {
		role   string
		method string
		path   string
		want   bool
	}{
		// A reader reads, and asks the questions that are asked with a POST.
		{reader, http.MethodGet, "/api/v2/resources", true},
		{reader, http.MethodGet, "/ocm/component", true},
		{reader, http.MethodGet, "/auth/user", true},
		{reader, http.MethodHead, "/api/v2/resources", true},
		{reader, "get", "/api/v2/resources", true},
		{reader, http.MethodPost, "/artefacts/metadata/query", true},
		{reader, http.MethodPost, "/api/v2/findings/query", true},
		{reader, http.MethodPost, "/api/v2/rescorings/proposals", true},
		{reader, http.MethodPost, "/api/v2/findings/query/more", false},
		{reader, http.MethodPost, "/prefix/api/v2/findings/query", false},
		{reader, http.MethodPost, "/api/v2/rescorings", false},
		{reader, http.MethodPost, "/rescore", false},
		{reader, http.MethodPut, "/artefacts/metadata", false},
		{reader, http.MethodDelete, "/api/v2/rescorings/1", false},
		{reader, http.MethodPatch, "/api/v2/scan-tasks/1", false},
		{reader, http.MethodOptions, "/api/v2/resources", false},
		// A writer does everything but decide which triage policy is in force.
		{writer, http.MethodGet, "/api/v2/resources", true},
		{writer, http.MethodPut, "/api/v2/scan-policies/p", true},
		{writer, http.MethodPost, "/api/v2/scan-tasks", true},
		{writer, http.MethodPatch, "/api/v2/scan-tasks/1", true},
		{writer, http.MethodDelete, "/artefacts/metadata", true},
		{writer, http.MethodPost, "/api/v2/scan-reports", false},
		{writer, http.MethodPost, "/api/v2/scan-report", true},
		{writer, http.MethodPost, "/api/v2/scans", true},
		{writer, http.MethodGet, "/api/v2/triage-policies", true},
		{writer, http.MethodPost, "/api/v2/triage-policies/abc/activate", false},
		{writer, http.MethodGet, "/api/v2/triage-policies/abc", false},
		{writer, http.MethodGet, "/api/v2/triage-policies/", false},
		{writer, http.MethodGet, "/api/v2/triage-policiesx", true},
		{writer, http.MethodOptions, "/api/v2/resources", false},
		{writer, "TRACE", "/api/v2/resources", false},
		// An admin does everything.
		{admin, http.MethodPost, "/api/v2/triage-policies/abc/activate", true},
		{admin, http.MethodDelete, "/anything/at/all", true},
		{admin, http.MethodOptions, "/api/v2/resources", true},
		// A scanner hands in reports and sees the scanners, nothing else.
		{scanner, http.MethodPost, "/api/v2/scan-reports", true},
		{scanner, http.MethodGet, "/api/v2/scanners", true},
		{scanner, http.MethodHead, "/api/v2/scanners", true},
		{scanner, http.MethodGet, "/api/v2/scan-reports", false},
		{scanner, http.MethodPost, "/api/v2/scanners", false},
		{scanner, http.MethodPost, "/api/v2/scan-reports/1", false},
		{scanner, http.MethodGet, "/api/v2/resources", false},
		{scanner, http.MethodGet, "/auth/user", false},
		// Nobody else does anything.
		{"owner", http.MethodGet, "/api/v2/resources", false},
		{"", http.MethodGet, "/api/v2/resources", false},
	} {
		t.Run(tt.role+" "+tt.method+" "+tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, auth.Permitted([]string{tt.role}, tt.method, tt.path))
		})
	}

	assert.False(t, auth.Permitted(nil, http.MethodGet, "/api/v2/resources"), "without a role nothing is permitted")
	assert.True(t, auth.Permitted([]string{scanner, reader}, http.MethodGet, "/api/v2/resources"), "one permitting role is enough")
	assert.Equal(t, []string{reader, writer, admin, scanner}, auth.PermittingRoles(http.MethodGet, "/api/v2/scanners"))
	assert.Equal(t, []string{admin}, auth.PermittingRoles(http.MethodPost, "/api/v2/triage-policies/h/activate"))
}

// TestAuthRBACDocument pins what is published about the roles: the four roles a role
// binding can grant, each with permissions that exist, and expressions every client
// reads the same.
func TestAuthRBACDocument(t *testing.T) {
	permissions := auth.Permissions()
	roles := auth.Roles()

	var names []string
	for _, role := range roles {
		names = append(names, role.Name)
		require.NotEmpty(t, role.Permissions)
		for _, permission := range role.Permissions {
			assert.Truef(t, slices.ContainsFunc(permissions, func(p auth.Permission) bool { return p.Name == permission }),
				"role %s names the permission %s, which does not exist", role.Name, permission)
		}
	}
	assert.Equal(t, odgv1alpha1.AccessRoles(), names)

	for _, permission := range permissions {
		require.NotEmpty(t, permission.Routes)
		require.NotEmpty(t, permission.Methods)
		for _, expression := range append(slices.Clone(permission.Routes), permission.Methods...) {
			assert.Truef(t, strings.HasPrefix(expression, "^(?:") && strings.HasSuffix(expression, ")$"),
				"%s: %q has to match as a whole also for a client that only searches with it", permission.Name, expression)
			assert.NotContainsf(t, expression, "(?!", "%s: Go cannot read a lookahead", permission.Name)
			_, err := regexp.Compile(expression)
			require.NoError(t, err)
		}
	}

	// What is returned is a copy.
	permissions[0].Routes[0] = "^nothing$"
	roles[0].Permissions[0] = "none"
	assert.True(t, auth.Permitted([]string{reader}, http.MethodGet, "/api/v2/resources"))
}

// TestAuthWriterRoutes checks the one expression of the table that is not written by
// hand: "every path that does not begin with /api/v2/triage-policies/".
func TestAuthWriterRoutes(t *testing.T) {
	const prefix = "/api/v2/triage-policies/"
	var routes *regexp.Regexp
	for _, permission := range auth.Permissions() {
		if permission.Name == auth.PermissionWriteAll {
			require.Len(t, permission.Routes, 1)
			routes = regexp.MustCompile(permission.Routes[0])
		}
	}
	require.NotNil(t, routes)

	probes := []string{"", "/", "x", "/x", "/api", "/api/v2/", "//api/v2/triage-policies/x", "/API/V2/TRIAGE-POLICIES/x", "/api/v2/triage-policies/.."}
	// Every prefix of the prefix, each also followed by something else, and the prefix
	// with every one of its characters changed.
	for i := 0; i <= len(prefix); i++ {
		probes = append(probes, prefix[:i], prefix[:i]+"x", prefix[:i]+"/", prefix[:i]+"/more/path", prefix[:i]+prefix)
		if i < len(prefix) {
			probes = append(probes, prefix[:i]+"_"+prefix[i+1:]+"abc/activate")
		}
	}
	for _, probe := range probes {
		assert.Equalf(t, !strings.HasPrefix(probe, prefix), routes.MatchString(probe), "%q", probe)
	}
}

func TestAuthRoutePath(t *testing.T) {
	for pattern, want := range map[string]string{
		"GET /api/v2/scanners":                         "/api/v2/scanners",
		"PATCH /api/v2/scan-tasks/{id}":                "/api/v2/scan-tasks/{id}",
		"POST /api/v2/triage-policies/{hash}/activate": "/api/v2/triage-policies/{hash}/activate",
		"GET /":                         "/",
		"/auth/user":                    "/auth/user",
		"GET  /auth/user":               "/auth/user",
		"odg.example.org/auth/user":     "/auth/user",
		"GET odg.example.org/auth/user": "/auth/user",
		"GET /files/{path...}":          "/files/{path...}",
		"":                              "/the/path/of/the/request",
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/the/path/of/the/request", nil)
		request.Pattern = pattern
		assert.Equalf(t, want, auth.RoutePath(request), "%q", pattern)
	}
}

// TestAuthPublicRoutes pins the list of the routes that need no authentication. It
// changes on purpose only: every entry is something anybody on the network may ask.
func TestAuthPublicRoutes(t *testing.T) {
	assert.Equal(t, []string{
		"GET /ready",
		"GET /healthz",
		"GET /metrics",
		"POST /auth",
		"GET /auth/configs",
		"GET /auth/oidc/login",
		"GET /auth/oidc/callback/{provider}",
		"POST /auth/refresh",
		"GET /auth/logout",
		"GET /.well-known/openid-configuration",
		"GET /openid/v1/jwks",
		"GET /profiles",
		"GET /api/v2/openapi.yaml",
		"GET /dynamic/config.js",
		"GET /",
	}, auth.PublicRoutes())

	for _, pattern := range auth.PublicRoutes() {
		assert.Truef(t, auth.IsPublic(pattern), "%q is public", pattern)
	}
	// The same paths with another method, the paths alone, and what lies beside or
	// below them.
	for _, pattern := range []string{
		"POST /ready", "GET /auth", "POST /auth/configs", "POST /auth/oidc/login", "POST /auth/oidc/callback/{provider}",
		"GET /auth/refresh", "POST /auth/logout", "DELETE /auth/logout", "PUT /profiles", "POST /",
		"/ready", "/auth", "/auth/configs", "/profiles", "/", "",
		"GET /auth/user", "GET /auth/rbac", "GET /auth/", "GET /authx", "GET /auth/configs/more", "GET /auth/refresh/",
		"GET /auth/oidc", "GET /auth/oidc/", "GET /auth/oidc/callback", "GET /auth/oidc/callback/", "GET /auth/oidc/callback/corp",
		"GET /auth/oidc/anything", "GET /auth/oidc/{anything...}", "GET /auth/oidcx/login",
		"GET /profiles/x", "GET /x/profiles", "GET /.well-known/openid-configurationx", "GET /Xwell-known/openid-configuration",
		"GET /openid/v1/jwks/x", "GET /api/v2/openapi.yamlx", "GET /api/v2/openapiXyaml", "GET /dynamic/configXjs", "GET /dynamic/config.js/x",
		"GET /api/v2/scanners", "POST /api/v2/scan-reports", "POST /artefacts/metadata/query", "GET /features",
		"GET /ready/x", "GET /healthzx", "GET /metrics/", "GET /{path...}", "GET example.org/", "GET example.org/profiles",
		"get /profiles", "GET\t/profiles", " GET /profiles",
	} {
		assert.Falsef(t, auth.IsPublic(pattern), "%q needs authentication", pattern)
	}
}
