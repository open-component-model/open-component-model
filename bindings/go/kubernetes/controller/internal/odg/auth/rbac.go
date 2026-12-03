package auth

import (
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// Permission lets its holder call the routes whose path matches one of Routes with a
// method that matches one of Methods. Both are regular expressions that match as a
// whole; they are written with their anchors, so that a client that only searches with
// them (the dashboard does) decides the same as the service.
type Permission struct {
	Name    string   `json:"name"`
	Routes  []string `json:"routes"`
	Methods []string `json:"methods"`
}

// Role is a named set of permissions. The roles are the ones a role binding of
// odg.config.ocm.software can grant.
type Role struct {
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
}

// The names of the built-in permissions.
const (
	// PermissionReadAll reads everything: GET on every route.
	PermissionReadAll = "read-all"
	// PermissionReadWithPost calls the routes that only read but take their question
	// in a request body.
	PermissionReadWithPost = "read-routes-with-post"
	// PermissionWriteAll reads and changes everything but what lies below
	// /api/v2/triage-policies/: which triage policy is in force is not for a writer to
	// decide.
	PermissionWriteAll = "write-all"
	// PermissionAdmin does everything.
	PermissionAdmin = "admin"
	// PermissionPushScanReports hands in scan reports.
	PermissionPushScanReports = "push-scan-reports"
	// PermissionListScanners lists the scanners.
	PermissionListScanners = "list-scanners"
)

// triagePolicies is the prefix of the routes a writer may not call.
const triagePolicies = "/api/v2/triage-policies/"

// scanReports is the route reports are pushed to, and scanReportsSARIF the one below it
// that takes them as SARIF logs. A report writes what every tenant shares, so that a
// writer, whose role is bound to tenants, may call neither: what begins with the first
// is outside what a writer writes.
const (
	scanReports      = "/api/v2/scan-reports"
	scanReportsSARIF = scanReports + "/sarif"
)

// uiPattern is the pattern the dashboard is mounted with: the catch-all for GET
// requests nothing else serves. What it serves are static files.
const uiPattern = "GET /"

// anything matches every path and every method.
const anything = ".*"

// permission is a permission with its expressions compiled.
type permission struct {
	Permission

	routes  []*regexp.Regexp
	methods []*regexp.Regexp
}

// rbac is the built-in table: who may call what. It is not configurable.
type rbac struct {
	permissions []permission
	roles       []Role
	// public holds the patterns of the routes that need no authentication.
	public map[string]struct{}
}

// builtin is the table of this binary.
var builtin = newRBAC()

// whole anchors a regular expression so that it matches only as a whole, also for a
// client that searches with it.
func whole(expression string) string {
	return "^(?:" + expression + ")$"
}

// outside returns a regular expression for every path that begins with none of the
// prefixes. The regular expressions of Go have no negative lookahead, and what is
// published has to mean the same to Go, JavaScript and Python: the expression spells the
// complement out, "does not start with the first character of any prefix, or goes on
// after such a character with something that begins with none of the rests".
func outside(prefixes ...string) string {
	expression, _ := complement(prefixes)
	return expression
}

// complement returns the expression of outside; false when one of the prefixes is
// empty, so that every path begins with it and none is outside.
func complement(prefixes []string) (string, bool) {
	rests := map[string][]string{}
	for _, prefix := range prefixes {
		if prefix == "" {
			return "", false
		}
		rests[prefix[:1]] = append(rests[prefix[:1]], prefix[1:])
	}
	firsts := slices.Sorted(maps.Keys(rests))
	class := "[^"
	for _, char := range firsts {
		// Inside a character class these four stand for something else than themselves.
		if strings.ContainsAny(char, `\]^-`) {
			class += `\`
		}
		class += char
	}
	alternatives := []string{class + "]" + anything}
	for _, char := range firsts {
		if rest, ok := complement(rests[char]); ok {
			alternatives = append(alternatives, regexp.QuoteMeta(char)+rest)
		}
	}
	return "(?:" + strings.Join(alternatives, "|") + ")?", true
}

// newRBAC builds the built-in table.
func newRBAC() *rbac {
	define := func(name string, routes, methods []string) permission {
		p := permission{Permission: Permission{Name: name}}
		for _, route := range routes {
			p.Routes = append(p.Routes, whole(route))
			p.routes = append(p.routes, regexp.MustCompile(whole(route)))
		}
		for _, method := range methods {
			p.Methods = append(p.Methods, whole(method))
			p.methods = append(p.methods, regexp.MustCompile(whole(method)))
		}
		return p
	}
	table := &rbac{
		public: map[string]struct{}{},
		permissions: []permission{
			define(PermissionReadAll, []string{anything}, []string{http.MethodGet}),
			define(PermissionReadWithPost,
				[]string{"/artefacts/metadata/query", "/api/v2/findings/query", "/api/v2/rescorings/proposals"},
				[]string{http.MethodPost}),
			define(PermissionWriteAll, []string{outside(triagePolicies, scanReports)},
				[]string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete}),
			define(PermissionAdmin, []string{anything}, []string{anything}),
			define(PermissionPushScanReports, []string{scanReports, scanReportsSARIF}, []string{http.MethodPost}),
			define(PermissionListScanners, []string{"/api/v2/scanners"}, []string{http.MethodGet}),
		},
		roles: []Role{
			{Name: odgv1alpha1.AccessReader, Permissions: []string{PermissionReadAll, PermissionReadWithPost}},
			{Name: odgv1alpha1.AccessWriter, Permissions: []string{PermissionWriteAll}},
			{Name: odgv1alpha1.AccessAdmin, Permissions: []string{PermissionAdmin}},
			{Name: odgv1alpha1.AccessScanner, Permissions: []string{PermissionPushScanReports, PermissionListScanners}},
		},
	}
	for _, pattern := range PublicRoutes() {
		table.public[pattern] = struct{}{}
	}
	return table
}

// PublicRoutes returns the routes that need no authentication, each as the pattern it
// is mounted with: a method and a path. A route is public when it is in this list, and
// only then: no route is public because of where its path lies, and none for another
// method than the one listed.
//
// "GET /" is the dashboard: the static files served for GET requests no other route
// takes. /ready, /healthz and /metrics are served by the process itself and never
// reach the authentication; they are listed because they are public all the same.
func PublicRoutes() []string {
	return []string{
		http.MethodGet + " /ready",
		http.MethodGet + " /healthz",
		http.MethodGet + " /metrics",
		patternAuth,
		patternConfigs,
		patternLogin,
		patternCallback,
		patternRefresh,
		patternLogout,
		patternOpenIDConfiguration,
		patternJWKS,
		http.MethodGet + " /profiles",
		http.MethodGet + " /api/v2/openapi.yaml",
		http.MethodGet + " /dynamic/config.js",
		uiPattern,
	}
}

// IsPublic reports whether the route with the given pattern (the pattern that routed a
// request, [http.Request.Pattern]) needs no authentication: it is one of
// [PublicRoutes]. A pattern without a method, which routes every method, is none; nor
// is one with a host.
func IsPublic(pattern string) bool {
	method, path, found := strings.Cut(pattern, " ")
	if !found {
		return false
	}
	_, public := builtin.public[method+" "+strings.TrimLeft(path, " \t")]
	return public
}

// RoutePath returns the path of the route a request was matched to: the path of its
// pattern ("/api/v2/scan-tasks/{id}" for the pattern "PATCH /api/v2/scan-tasks/{id}"),
// or the path of the request when no pattern routed it.
//
// Whether a role permits a request is decided for this path as well as for the path
// of the request. The two are not the same text: the path of a request is what its
// address decodes to, and an address can be written so that it decodes to a path the
// router did not see (an escaped slash is no separator for the router). What a request
// may do is what both paths permit.
func RoutePath(r *http.Request) string {
	if r.Pattern == "" {
		return r.URL.Path
	}
	route := r.Pattern
	if _, rest, found := strings.Cut(route, " "); found {
		route = strings.TrimLeft(rest, " ")
	}
	// A pattern may name a host in front of its path.
	if i := strings.Index(route, "/"); i > 0 {
		route = route[i:]
	}
	return route
}

// Permissions returns the built-in permissions.
func Permissions() []Permission {
	permissions := make([]Permission, 0, len(builtin.permissions))
	for _, p := range builtin.permissions {
		permissions = append(permissions, Permission{
			Name: p.Name, Routes: slices.Clone(p.Routes), Methods: slices.Clone(p.Methods),
		})
	}
	return permissions
}

// Roles returns the built-in roles.
func Roles() []Role {
	roles := make([]Role, 0, len(builtin.roles))
	for _, role := range builtin.roles {
		roles = append(roles, Role{Name: role.Name, Permissions: slices.Clone(role.Permissions)})
	}
	return roles
}

// rbacMethod returns the method a request is checked as. HEAD is GET without the body
// of the answer, and is served by the same routes.
func rbacMethod(method string) string {
	method = strings.ToUpper(method)
	if method == http.MethodHead {
		return http.MethodGet
	}
	return method
}

func (p *permission) permits(method, path string) bool {
	matches := func(expressions []*regexp.Regexp, value string) bool {
		return slices.ContainsFunc(expressions, func(e *regexp.Regexp) bool { return e.MatchString(value) })
	}
	return matches(p.routes, path) && matches(p.methods, method)
}

// permissionsOf returns the permissions of the given roles, each once, in the order of
// the table.
func (t *rbac) permissionsOf(roles []string) []*permission {
	var names []string
	for _, role := range t.roles {
		if slices.Contains(roles, role.Name) {
			names = append(names, role.Permissions...)
		}
	}
	var permissions []*permission
	for i := range t.permissions {
		if slices.Contains(names, t.permissions[i].Name) {
			permissions = append(permissions, &t.permissions[i])
		}
	}
	return permissions
}

// Permitted reports whether one of the roles may call the route with the given path
// with the method. Which tenants the role is held for plays no part here: what a
// principal sees and may change of a route it may call is decided per object, by the
// services.
func Permitted(roles []string, method, path string) bool {
	method = rbacMethod(method)
	for _, p := range builtin.permissionsOf(roles) {
		if p.permits(method, path) {
			return true
		}
	}
	return false
}

// PermittingRoles returns the roles that may call the route with the given path with
// the method, in the order of [odgv1alpha1.AccessRoles].
func PermittingRoles(method, path string) []string {
	var roles []string
	for _, role := range odgv1alpha1.AccessRoles() {
		if Permitted([]string{role}, method, path) {
			roles = append(roles, role)
		}
	}
	return roles
}

// roleNames returns the roles of bindings, each once, in the order of
// [odgv1alpha1.AccessRoles].
func roleNames(bindings []Binding) []string {
	var names []string
	for _, role := range odgv1alpha1.AccessRoles() {
		if slices.ContainsFunc(bindings, func(b Binding) bool { return b.Role() == role }) {
			names = append(names, role)
		}
	}
	return names
}
