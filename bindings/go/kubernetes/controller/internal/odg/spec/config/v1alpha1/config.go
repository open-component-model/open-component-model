package v1alpha1

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

const (
	// ConfigType defines the type identifier for the configuration of the Open Delivery
	// Gear service.
	ConfigType = "odg.config.ocm.software"
)

// Role names one of the roles a process of the service can run.
//
// +ocm:jsonschema-gen:enum=api,scheduler,dispatcher
type Role string

const (
	// RoleAPI serves the REST API, the legacy routes and the user interface.
	RoleAPI Role = "api"
	// RoleScheduler expands scan policies, triggers re-matches, computes summaries and
	// runs maintenance and long-running operations.
	RoleScheduler Role = "scheduler"
	// RoleDispatcher works off the scan queue: it sends content to the scanner services.
	RoleDispatcher Role = "dispatcher"
)

// Roles returns every role there is, which is also what a process runs when its
// configuration names none.
func Roles() []Role {
	return []Role{RoleAPI, RoleScheduler, RoleDispatcher}
}

// The roles a role binding can grant.
const (
	// AccessReader may read.
	AccessReader = "reader"
	// AccessWriter may read and change everything but the triage policy in force.
	AccessWriter = "writer"
	// AccessAdmin may do everything.
	AccessAdmin = "admin"
	// AccessScanner may push scan reports.
	AccessScanner = "scanner"
)

// AccessRoles returns every role a role binding can grant.
func AccessRoles() []string {
	return []string{AccessReader, AccessWriter, AccessAdmin, AccessScanner}
}

// SubjectOIDCSub is the one type of subject a role binding can name: the "sub" claim of
// a token of the provider the binding belongs to.
const SubjectOIDCSub = "oidc-sub"

// The TLS modes of the database connection.
const (
	// SSLModeDisable connects without TLS.
	SSLModeDisable = "disable"
	// SSLModeRequire connects with TLS and does not verify the server certificate.
	SSLModeRequire = "require"
	// SSLModeVerifyCA verifies that the server certificate is signed by a trusted CA.
	SSLModeVerifyCA = "verify-ca"
	// SSLModeVerifyFull also verifies that the certificate is the one of the host.
	SSLModeVerifyFull = "verify-full"
)

// Defaults LookupConfig applies to settings that are not configured.
const (
	// DefaultBindAddress is the default of Server.BindAddress.
	DefaultBindAddress = ":8082"
	// DefaultShutdownGrace is the default of Server.ShutdownGrace.
	DefaultShutdownGrace = serverspec.DefaultShutdownGrace
	// DefaultDatabasePort is the default of Database.Port.
	DefaultDatabasePort = 5432
	// DefaultSSLMode is the default of Database.SSLMode.
	DefaultSSLMode = SSLModeRequire
	// DefaultMaxConns is the default of Database.MaxConns.
	DefaultMaxConns = 16
	// DefaultTenants is the default of RoleBinding.Tenants: every tenant, and what
	// belongs to none.
	DefaultTenants = ".*"
	// DefaultSessionMaxAge is the default of Auth.SessionMaxAge.
	DefaultSessionMaxAge = 24 * time.Hour
)

// The bounds of Auth.SessionMaxAge.
const (
	// MinSessionMaxAge is the shortest a browser session can be configured to last.
	MinSessionMaxAge = 5 * time.Minute
	// MaxSessionMaxAge is the longest a browser session can be configured to last: 183
	// days, the lifetime of a refresh token.
	MaxSessionMaxAge = 4380 * time.Hour
)

// DefaultScopes returns the default of OIDCProvider.Scopes.
func DefaultScopes() []string {
	return []string{"openid", "email", "profile"}
}

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// name is the shape of the names this configuration introduces (OIDC providers). They
// appear in URLs.
var name = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Config configures a process of the Open Delivery Gear service.
//
// Example:
//
//	type: odg.config.ocm.software/v1alpha1
//	roles: [api, scheduler, dispatcher]
//	server:
//	  bindAddress: ":8082"
//	  baseURL: https://odg.example.org
//	database:
//	  host: odg-postgres
//	  name: odg
//	  sslMode: verify-full
//	auth:
//	  sessionKeys: [odg-session]
//	  sessionMaxAge: 24h
//	  oidc:
//	    - name: corp
//	      issuer: https://idp.example.org
//	      clientID: odg
//	      roleBindings:
//	        - subjects: [{type: oidc-sub, name: ".*"}]
//	          roles: [reader]
//	retention:
//	  scans: 0s
//	  events: 0s
//	  evidence: 0s
//	# Optional. Without it the scan policies of every tenant may read from everywhere
//	# the service can.
//	tenants:
//	  - pattern: "prod-eu-1/team-a"
//	    repositories: [ghcr.io/acme, "*.pkg.dev/acme-prod", "registry.example.org:5000"]
//
// The login of the database, the client secrets of the OIDC providers and the session
// keys are no part of it: they are resolved from credentials.config.ocm.software.
//
// The deep copy is generated by deepcopy-gen as for every typed OCM configuration.
// controller-gen, which generates deep copies below kubernetes/controller as well, is
// told to leave the types of this package alone.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=odg.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=odg.config.ocm.software
	Type runtime.Type `json:"type"`

	// Roles are the roles this process runs. Default: all of them. An empty list is
	// the same as none configured.
	Roles []Role `json:"roles,omitempty"`

	// Server configures the listener of the process. Every role serves /healthz, /ready
	// and /metrics on it; the api role serves the API there as well.
	Server *Server `json:"server,omitzero"`

	// Database says where the PostgreSQL database of the service is.
	Database *Database `json:"database,omitzero"`

	// Auth configures who may use the API.
	Auth *Auth `json:"auth,omitzero"`

	// Retention configures how long history and evidence are kept. Assessment data
	// (findings, rescorings, assessments, SBOMs) is kept regardless.
	Retention *Retention `json:"retention,omitzero"`

	// Tenants restrict where the scan policies of tenants may read from: the service
	// reads with its own credentials, which may reach more than a tenant is meant to
	// see. The entries whose pattern matches a tenant apply to it together: the tenant
	// may read what any of them names. A tenant no entry matches is not restricted, so
	// that without this setting everything is allowed. Of several configuration entries
	// the last one with a list wins as a whole.
	Tenants []Tenant `json:"tenants,omitempty"`
}

// Server configures the listener of a process.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Server struct {
	// BindAddress is the address the process listens on as "host:port" or ":port".
	// Default: ":8082".
	BindAddress string `json:"bindAddress,omitempty"`

	// BaseURL is the URL under which users and API clients reach the service, for
	// example https://odg.example.org. It is the issuer of the session tokens and the
	// target of login redirects. Required for the api role. It must be an https URL
	// unless its host is localhost or 127.0.0.1 or authentication is disabled: over
	// http a browser gets the cookies of a session without the Secure attribute.
	BaseURL string `json:"baseURL,omitempty"`

	// AllowedOrigins are the origins ("https://ui.example.org") besides the one of
	// BaseURL that browsers may call the API from and that a login may redirect to.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`

	// TLS makes the process serve HTTPS. Without it the process serves HTTP/1.1 and
	// cleartext HTTP/2.
	TLS *serverspec.TLS `json:"tls,omitzero"`

	// ShutdownGrace is how long the process waits for running requests and for its
	// roles to stop when it is told to end. Default: 25s.
	ShutdownGrace *typesv1.Duration `json:"shutdownGrace,omitzero"`
}

// Database says where the PostgreSQL database is. User and password are resolved from
// the credentials of the consumer identity PostgreSQL/v1 with this host, port and name
// (as path).
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Database struct {
	// Host is the host name of the database server. Required.
	Host string `json:"host,omitempty"`

	// Port is the port of the database server. Default: 5432.
	// +ocm:jsonschema-gen:minimum=0
	// +ocm:jsonschema-gen:maximum=65535
	Port int `json:"port,omitempty"`

	// Name is the name of the database. Required.
	Name string `json:"name,omitempty"`

	// SSLMode is the TLS mode of the connection: disable, require, verify-ca or
	// verify-full. Default: require.
	// +ocm:jsonschema-gen:enum=disable,require,verify-ca,verify-full
	SSLMode string `json:"sslMode,omitempty"`

	// MaxConns is the size of the connection pool of this process. The pools of all
	// processes together must stay below max_connections of the server. Default: 16.
	// +ocm:jsonschema-gen:minimum=0
	MaxConns int32 `json:"maxConns,omitempty"`
}

// Auth configures who may use the API.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Auth struct {
	// Disabled turns authentication off: every request is made as the user "anonymous"
	// with the role admin for all tenants. Meant for development. Default: false.
	Disabled *bool `json:"disabled,omitzero"`

	// SessionKeys are the names of the keys session tokens are signed with: the first
	// signs, all verify. A key is resolved from the credentials of the consumer identity
	// {type: RSA/v1, algorithm: RSASSA-PKCS1-V1_5, signature: <name>}. Without a key the
	// process makes one up, which only works for a single replica.
	SessionKeys []string `json:"sessionKeys,omitempty"`

	// SessionMaxAge is how long a browser session lasts: a browser session ends this
	// long after its OIDC login, however often it was refreshed, and the user logs in
	// again. Between 5m and 4380h (183 days, the lifetime of a refresh token).
	// Default: 24h.
	SessionMaxAge *typesv1.Duration `json:"sessionMaxAge,omitzero"`

	// OIDC are the OpenID Connect providers users log in with and machine clients
	// present tokens of. No provider may have the base URL of the service as its
	// issuer, and no two providers the same issuer.
	OIDC []OIDCProvider `json:"oidc,omitempty"`
}

// OIDCProvider configures one OpenID Connect provider.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type OIDCProvider struct {
	// Name identifies the provider. It must be a DNS-1123 label (lower case letters,
	// digits and "-", at most 63 characters).
	Name string `json:"name"`

	// Issuer is the issuer URL of the provider. It must be an https URL unless its host
	// is localhost or 127.0.0.1.
	Issuer string `json:"issuer"`

	// ClientID is the client the service is registered as. Its secret, when it has one,
	// is resolved from the credentials of the consumer identity OIDCClient/v1 of the
	// issuer and this id; without one the service is a public client (PKCE only).
	ClientID string `json:"clientID"`

	// Audiences are the audiences accepted in tokens machine clients present.
	// Default: the client id.
	Audiences []string `json:"audiences,omitempty"`

	// Scopes are the scopes asked for at login. Default: openid, email, profile.
	Scopes []string `json:"scopes,omitempty"`

	// RoleBindings say what the subjects of this provider may do. A subject no binding
	// names cannot log in.
	RoleBindings []RoleBinding `json:"roleBindings,omitempty"`
}

// RoleBinding grants roles to subjects, for the tenants it names.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type RoleBinding struct {
	// Subjects are who the binding applies to.
	Subjects []Subject `json:"subjects"`

	// Roles are the roles granted: reader, writer, admin or scanner.
	Roles []string `json:"roles"`

	// Tenants are regular expressions that must match the name of a tenant as a whole
	// for the roles to apply to it. What belongs to no tenant (uploads, imports) is
	// matched as the empty name. Default: [".*"].
	Tenants []string `json:"tenants,omitempty"`
}

// Subject names who a role binding applies to.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Subject struct {
	// Type is the type of the subject. The only one is "oidc-sub".
	// +ocm:jsonschema-gen:enum=oidc-sub
	Type string `json:"type"`

	// Name is a regular expression that must match the "sub" claim as a whole.
	Name string `json:"name"`
}

// Retention configures how long history and evidence are kept. History is stored in
// monthly partitions, and a partition is dropped as a whole once all of it is older.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Retention struct {
	// Scans is how long the history of executed scans is kept. Default: 0s, which
	// means forever.
	Scans *typesv1.Duration `json:"scans,omitzero"`

	// Events is how long the event history is kept. Default: 0s, which means forever.
	Events *typesv1.Duration `json:"events,omitzero"`

	// Evidence is how long evidence, that is what scanners delivered, is kept at
	// least. Evidence is removed when it is older than this and nothing references it
	// any more: no scan of the history that is kept (Scans), and no artifact as the
	// last report about it. It therefore takes effect together with a retention of
	// the scans, and the evidence of what is still known about an artifact stays.
	// Default: 0s, which means forever.
	Evidence *typesv1.Duration `json:"evidence,omitzero"`
}

// Tenant restricts where the scan policies of the tenants it names may read from.
//
// +kubebuilder:object:generate=false
// +k8s:deepcopy-gen=true
type Tenant struct {
	// Pattern is a regular expression that must match the name of a tenant as a whole
	// for the entry to apply to it, as the tenants of a role binding. What belongs to
	// no tenant has the empty name, which ".*" matches as well.
	Pattern string `json:"pattern"`

	// Repositories are the locations the tenants may read from, each written as
	// "host[:port][/path]" without a scheme: the OCM repository of a scan policy and
	// every resource access that is downloaded must be at one of them.
	//
	//   - The host is matched exactly and without regard to case. "*." in front of it
	//     stands for exactly one more label: "*.example.org" allows "a.example.org",
	//     and neither "example.org" nor "a.b.example.org". An IPv6 address is written
	//     in brackets.
	//   - Without a port, the default port of the scheme that is read with is meant
	//     (":443" is the same as none); another port must be named.
	//   - The path is a prefix of whole segments: "ghcr.io/acme" allows
	//     "ghcr.io/acme" and "ghcr.io/acme/app", and not "ghcr.io/acme-evil". Without
	//     a path the whole host is allowed.
	//   - "*" alone allows everything, also what has no location (an archive).
	//
	// There are no other wildcards and no regular expressions: a path with one of
	// "*?[]{}()|^$" is refused. The list is required: an empty list ("[]") allows
	// nothing.
	Repositories []string `json:"repositories"`
}

// ErrNotConfigured is matched by the error of LookupConfig for a configuration without
// an odg.config.ocm.software entry.
var ErrNotConfigured = errors.New("the configuration has no " + ConfigType + " entry")

// CompilePattern compiles a regular expression of the configuration (a subject name or
// a tenant) so that it matches only as a whole.
//
// The pattern has to be a regular expression on its own: "a)|(b" is refused, although
// the parentheses that make it match as a whole would close and open again around it.
func CompilePattern(pattern string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(pattern); err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + pattern + ")$")
}

// HasRole reports whether the process runs the role.
func (c *Config) HasRole(role Role) bool {
	if c == nil {
		return false
	}
	if len(c.Roles) == 0 {
		return slices.Contains(Roles(), role)
	}
	return slices.Contains(c.Roles, role)
}

// IsDisabled reports whether authentication is turned off.
func (a *Auth) IsDisabled() bool {
	return a != nil && a.Disabled != nil && *a.Disabled
}

// Provider returns the OIDC provider with the given name.
func (a *Auth) Provider(name string) (OIDCProvider, bool) {
	if a == nil {
		return OIDCProvider{}, false
	}
	if i := slices.IndexFunc(a.OIDC, func(p OIDCProvider) bool { return p.Name == name }); i >= 0 {
		return a.OIDC[i], true
	}
	return OIDCProvider{}, false
}

// URL returns the base URL without trailing slashes, ready to have a path appended.
func (s *Server) URL() string {
	if s == nil {
		return ""
	}
	return strings.TrimRight(s.BaseURL, "/")
}

// Validate checks the configuration as a whole. A value that is not set stands for "not
// configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. An entry that is going to be merged with others is
// not complete: what it leaves out may come from another entry, so that what is required
// is only checked for the merged configuration.
func (c *Config) validate(complete bool) error {
	var errs []error
	seen := make(map[Role]struct{}, len(c.Roles))
	for i, role := range c.Roles {
		if !slices.Contains(Roles(), role) {
			errs = append(errs, fmt.Errorf("roles[%d]: unknown role %q, must be one of %v", i, role, Roles()))
			continue
		}
		if _, ok := seen[role]; ok {
			errs = append(errs, fmt.Errorf("roles[%d]: role %q is named twice", i, role))
		}
		seen[role] = struct{}{}
	}
	errs = append(errs, c.Server.validate(complete), c.Database.validate(complete), c.Auth.validate(), c.Retention.validate(), validateTenants(c.Tenants))
	if complete {
		if c.HasRole(RoleAPI) {
			if c.Server == nil || c.Server.BaseURL == "" {
				errs = append(errs, fmt.Errorf("server.baseURL is required for the role %q", RoleAPI))
			}
			if !c.Auth.IsDisabled() && (c.Auth == nil || len(c.Auth.OIDC) == 0) {
				errs = append(errs, fmt.Errorf("auth.oidc: the role %q needs an OIDC provider, nobody could use the API without one (auth.disabled turns authentication off)", RoleAPI))
			}
		}
		errs = append(errs, c.validateLogin())
	}
	return errors.Join(errs...)
}

// validateLogin checks what the base URL and the providers only say together, and only
// once it is known whether authentication is on: users log in at the base URL, and its
// session tokens must be told from the tokens of every provider.
func (c *Config) validateLogin() error {
	if c.Auth.IsDisabled() {
		return nil
	}
	var errs []error
	base := ""
	if c.Server != nil && c.Server.BaseURL != "" {
		// A base URL that is none is reported by the check of the server section.
		if parsed, err := parseURL(c.Server.BaseURL, true); err == nil {
			if parsed.Scheme != "https" && !thisMachine(parsed.Hostname()) {
				errs = append(errs, fmt.Errorf("invalid server.baseURL %q: must be an https:// URL unless the host is localhost or 127.0.0.1 "+
					"or authentication is off (auth.disabled): over http the cookies of a session lack the Secure attribute", c.Server.BaseURL))
			}
			base = site(parsed)
		}
	}
	if c.Auth == nil {
		return errors.Join(errs...)
	}
	issuers := make(map[string]string, len(c.Auth.OIDC))
	for i, p := range c.Auth.OIDC {
		// An issuer that is none is reported by the check of the provider.
		parsed, err := parseIssuer(p.Issuer)
		if err != nil {
			continue
		}
		issuer := site(parsed)
		if issuer == base {
			errs = append(errs, fmt.Errorf("auth.oidc[%d]: provider %q has the base URL of the service (server.baseURL) as its issuer: "+
				"the service does not accept its own session tokens as tokens of a provider", i, p.Name))
		}
		if other, ok := issuers[issuer]; ok {
			errs = append(errs, fmt.Errorf("auth.oidc[%d]: providers %q and %q have the same issuer %q: a token says who issued it, "+
				"not which entry it is for", i, other, p.Name, p.Issuer))
			continue
		}
		issuers[issuer] = p.Name
	}
	return errors.Join(errs...)
}

// site returns an http or https URL in the one spelling two URLs of the same place
// share: scheme and host in lower case, without the default port of the scheme, without
// trailing slashes.
func site(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	switch port := u.Port(); {
	case port != "" && (u.Scheme != "http" || port != "80") && (u.Scheme != "https" || port != "443"):
		host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}

// thisMachine reports whether the host of a URL is the machine itself, the one place
// http is accepted for where https is asked for.
func thisMachine(host string) bool {
	return host == "localhost" || host == "127.0.0.1"
}

// validateTenants checks the entries the way they are used: by compiling them.
func validateTenants(tenants []Tenant) error {
	_, err := CompileAccess(tenants)
	return err
}

// listener returns the settings the server shares with every scanner service, which
// are checked, merged and defaulted in one place.
func (s *Server) listener() *serverspec.Server {
	if s == nil {
		return nil
	}
	return &serverspec.Server{BindAddress: s.BindAddress, TLS: s.TLS, ShutdownGrace: s.ShutdownGrace}
}

func (s *Server) validate(complete bool) error {
	if s == nil {
		return nil
	}
	errs := []error{s.listener().Validate(complete)}
	if s.BaseURL != "" {
		if _, err := parseURL(s.BaseURL, true); err != nil {
			errs = append(errs, fmt.Errorf("invalid server.baseURL %q: %w", s.BaseURL, err))
		}
	}
	for i, origin := range s.AllowedOrigins {
		if _, err := parseURL(origin, false); err != nil {
			errs = append(errs, fmt.Errorf("invalid server.allowedOrigins[%d] %q: %w", i, origin, err))
		}
	}
	return errors.Join(errs...)
}

// parseURL checks an http or https URL with a host and without user, query and
// fragment, and returns it. An origin has no path either.
func parseURL(raw string, path bool) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, err
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return nil, errors.New("must be an http:// or https:// URL")
	case parsed.Hostname() == "":
		return nil, errors.New("the URL has no host")
	case parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "":
		return nil, errors.New("must not have a user, a query or a fragment")
	case !path && strings.Trim(parsed.Path, "/") != "":
		return nil, errors.New("an origin has no path")
	}
	return parsed, nil
}

func (d *Database) validate(complete bool) error {
	var errs []error
	if complete {
		if d == nil || d.Host == "" {
			errs = append(errs, errors.New("database.host is required"))
		}
		if d == nil || d.Name == "" {
			errs = append(errs, errors.New("database.name is required"))
		}
	}
	if d == nil {
		return errors.Join(errs...)
	}
	if d.Port < 0 || d.Port > 65535 {
		errs = append(errs, fmt.Errorf("invalid value for database.port: %d, must be between 1 and 65535 (0 means the default of %d)", d.Port, DefaultDatabasePort))
	}
	if d.SSLMode != "" && !slices.Contains([]string{SSLModeDisable, SSLModeRequire, SSLModeVerifyCA, SSLModeVerifyFull}, d.SSLMode) {
		errs = append(errs, fmt.Errorf("invalid value for database.sslMode: %q, must be one of %s, %s, %s, %s",
			d.SSLMode, SSLModeDisable, SSLModeRequire, SSLModeVerifyCA, SSLModeVerifyFull))
	}
	if d.MaxConns < 0 {
		errs = append(errs, fmt.Errorf("invalid value for database.maxConns: %d, must not be negative (0 means the default of %d)", d.MaxConns, DefaultMaxConns))
	}
	return errors.Join(errs...)
}

func (a *Auth) validate() error {
	if a == nil {
		return nil
	}
	var errs []error
	keys := make(map[string]struct{}, len(a.SessionKeys))
	for i, key := range a.SessionKeys {
		if key == "" {
			errs = append(errs, fmt.Errorf("auth.sessionKeys[%d]: the name is empty", i))
			continue
		}
		if _, ok := keys[key]; ok {
			errs = append(errs, fmt.Errorf("auth.sessionKeys[%d]: duplicate session key %q", i, key))
		}
		keys[key] = struct{}{}
	}
	if age := a.SessionMaxAge; age != nil && (time.Duration(*age) < MinSessionMaxAge || time.Duration(*age) > MaxSessionMaxAge) {
		errs = append(errs, fmt.Errorf("invalid value for auth.sessionMaxAge: %s, must be between %s and %s",
			time.Duration(*age), MinSessionMaxAge, MaxSessionMaxAge))
	}
	names := make(map[string]struct{}, len(a.OIDC))
	for i := range a.OIDC {
		p := &a.OIDC[i]
		if err := p.validate(); err != nil {
			errs = append(errs, fmt.Errorf("auth.oidc[%d]: %w", i, err))
			continue
		}
		if _, ok := names[p.Name]; ok {
			errs = append(errs, fmt.Errorf("auth.oidc[%d]: duplicate provider name %q", i, p.Name))
		}
		names[p.Name] = struct{}{}
	}
	return errors.Join(errs...)
}

func (p *OIDCProvider) validate() error {
	if !name.MatchString(p.Name) {
		return fmt.Errorf("invalid provider name %q: must be a DNS-1123 label (lower case letters, digits and '-', at most 63 characters)", p.Name)
	}
	var errs []error
	if _, err := parseIssuer(p.Issuer); err != nil {
		errs = append(errs, fmt.Errorf("invalid issuer %q: %w", p.Issuer, err))
	}
	if p.ClientID == "" {
		errs = append(errs, errors.New("clientID is required"))
	}
	for i, audience := range p.Audiences {
		if audience == "" {
			errs = append(errs, fmt.Errorf("audiences[%d]: the audience is empty", i))
		}
	}
	for i, scope := range p.Scopes {
		if scope == "" || strings.ContainsAny(scope, " \t\n") {
			errs = append(errs, fmt.Errorf("scopes[%d]: invalid scope %q", i, scope))
		}
	}
	for i := range p.RoleBindings {
		if err := p.RoleBindings[i].validate(); err != nil {
			errs = append(errs, fmt.Errorf("roleBindings[%d]: %w", i, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("provider %q: %w", p.Name, err)
	}
	return nil
}

// parseIssuer checks an issuer URL and returns it: https, or http for a host that is
// this machine.
func parseIssuer(issuer string) (*url.URL, error) {
	parsed, err := parseURL(issuer, true)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "https" && !thisMachine(parsed.Hostname()) {
		return nil, errors.New("must be an https:// URL unless the host is localhost or 127.0.0.1")
	}
	return parsed, nil
}

func (b *RoleBinding) validate() error {
	var errs []error
	if len(b.Subjects) == 0 {
		errs = append(errs, errors.New("subjects: at least one subject is required"))
	}
	for i, subject := range b.Subjects {
		if subject.Type != SubjectOIDCSub {
			errs = append(errs, fmt.Errorf("subjects[%d]: invalid type %q, must be %q", i, subject.Type, SubjectOIDCSub))
		}
		if subject.Name == "" {
			errs = append(errs, fmt.Errorf("subjects[%d]: name is required", i))
		} else if _, err := CompilePattern(subject.Name); err != nil {
			errs = append(errs, fmt.Errorf("subjects[%d]: invalid name %q: %w", i, subject.Name, err))
		}
	}
	if len(b.Roles) == 0 {
		errs = append(errs, errors.New("roles: at least one role is required"))
	}
	for i, role := range b.Roles {
		if !slices.Contains(AccessRoles(), role) {
			errs = append(errs, fmt.Errorf("roles[%d]: unknown role %q, must be one of %v", i, role, AccessRoles()))
		}
	}
	for i, tenant := range b.Tenants {
		if _, err := CompilePattern(tenant); err != nil {
			errs = append(errs, fmt.Errorf("tenants[%d]: invalid pattern %q: %w", i, tenant, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Retention) validate() error {
	if r == nil {
		return nil
	}
	return errors.Join(
		notNegative("retention.scans", r.Scans), notNegative("retention.events", r.Events), notNegative("retention.evidence", r.Evidence))
}

// notNegative rejects a configured duration below zero.
func notNegative(name string, d *typesv1.Duration) error {
	if d != nil && time.Duration(*d) < 0 {
		return fmt.Errorf("invalid value for %s: %s, must be zero (keep forever) or positive", name, time.Duration(*d))
	}
	return nil
}

// LookupConfig merges every odg configuration in cfg, validates the result and applies
// the defaults.
//
// A process cannot run without this configuration: for a configuration without an entry,
// and for a nil cfg, the error matches ErrNotConfigured. In the result every section,
// every duration and Auth.Disabled are set; Tenants has no default, without it nobody
// is restricted.
func LookupConfig(cfg *genericv1.Config) (*Config, error) {
	var cfgs []*Config
	if cfg != nil {
		filtered, err := genericv1.Filter(cfg, &genericv1.FilterOptions{
			ConfigTypes: []runtime.Type{
				runtime.NewVersionedType(ConfigType, Version),
				runtime.NewUnversionedType(ConfigType),
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to filter config: %w", err)
		}
		cfgs = make([]*Config, 0, len(filtered.Configurations))
		for _, entry := range filtered.Configurations {
			var config Config
			if err := Scheme.Convert(entry, &config); err != nil {
				return nil, fmt.Errorf("failed to decode odg config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid odg config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}
	if len(cfgs) == 0 {
		return nil, ErrNotConfigured
	}

	merged := Merge(cfgs...)
	// What is required may come from any entry: only the merged configuration can be
	// checked for it.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid odg config: %w", err)
	}
	merged.applyDefaults()
	return merged, nil
}

// Merge merges the provided configs into a single config. For every setting the last
// configured value wins; a list is a setting as a whole, the tenants included. OIDC
// providers are merged by name: a later provider replaces an earlier one of the same
// name as a whole.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		if len(c.Roles) > 0 {
			merged.Roles = slices.Clone(c.Roles)
		}
		if s := c.Server; s != nil {
			if merged.Server == nil {
				merged.Server = new(Server)
			}
			listener := serverspec.Merge(merged.Server.listener(), s.listener())
			merged.Server.BindAddress, merged.Server.TLS, merged.Server.ShutdownGrace = listener.BindAddress, listener.TLS, listener.ShutdownGrace
			if s.BaseURL != "" {
				merged.Server.BaseURL = s.BaseURL
			}
			if len(s.AllowedOrigins) > 0 {
				merged.Server.AllowedOrigins = slices.Clone(s.AllowedOrigins)
			}
		}
		if d := c.Database; d != nil {
			if merged.Database == nil {
				merged.Database = new(Database)
			}
			if d.Host != "" {
				merged.Database.Host = d.Host
			}
			if d.Port != 0 {
				merged.Database.Port = d.Port
			}
			if d.Name != "" {
				merged.Database.Name = d.Name
			}
			if d.SSLMode != "" {
				merged.Database.SSLMode = d.SSLMode
			}
			if d.MaxConns != 0 {
				merged.Database.MaxConns = d.MaxConns
			}
		}
		if a := c.Auth; a != nil {
			if merged.Auth == nil {
				merged.Auth = new(Auth)
			}
			if a.Disabled != nil {
				merged.Auth.Disabled = new(*a.Disabled)
			}
			if len(a.SessionKeys) > 0 {
				merged.Auth.SessionKeys = slices.Clone(a.SessionKeys)
			}
			if a.SessionMaxAge != nil {
				merged.Auth.SessionMaxAge = typesv1.NewDuration(time.Duration(*a.SessionMaxAge))
			}
			for _, p := range a.OIDC {
				p = *p.DeepCopy()
				if i := slices.IndexFunc(merged.Auth.OIDC, func(m OIDCProvider) bool { return m.Name == p.Name }); i >= 0 {
					merged.Auth.OIDC[i] = p
				} else {
					merged.Auth.OIDC = append(merged.Auth.OIDC, p)
				}
			}
		}
		if r := c.Retention; r != nil {
			if merged.Retention == nil {
				merged.Retention = new(Retention)
			}
			if r.Scans != nil {
				merged.Retention.Scans = r.Scans
			}
			if r.Events != nil {
				merged.Retention.Events = r.Events
			}
			if r.Evidence != nil {
				merged.Retention.Evidence = r.Evidence
			}
		}
		if len(c.Tenants) > 0 {
			merged.Tenants = make([]Tenant, len(c.Tenants))
			for i := range c.Tenants {
				c.Tenants[i].DeepCopyInto(&merged.Tenants[i])
			}
		}
	}

	return merged
}

// applyDefaults sets what is not configured to its default.
func (c *Config) applyDefaults() {
	if len(c.Roles) == 0 {
		c.Roles = Roles()
	}
	if c.Server == nil {
		c.Server = new(Server)
	}
	if c.Server.BindAddress == "" {
		c.Server.BindAddress = DefaultBindAddress
	}
	if c.Server.ShutdownGrace == nil {
		c.Server.ShutdownGrace = typesv1.NewDuration(DefaultShutdownGrace)
	}
	if c.Database == nil {
		c.Database = new(Database)
	}
	if c.Database.Port == 0 {
		c.Database.Port = DefaultDatabasePort
	}
	if c.Database.SSLMode == "" {
		c.Database.SSLMode = DefaultSSLMode
	}
	if c.Database.MaxConns == 0 {
		c.Database.MaxConns = DefaultMaxConns
	}
	if c.Auth == nil {
		c.Auth = new(Auth)
	}
	if c.Auth.Disabled == nil {
		c.Auth.Disabled = new(false)
	}
	if c.Auth.SessionMaxAge == nil {
		c.Auth.SessionMaxAge = typesv1.NewDuration(DefaultSessionMaxAge)
	}
	for i := range c.Auth.OIDC {
		p := &c.Auth.OIDC[i]
		if len(p.Audiences) == 0 {
			p.Audiences = []string{p.ClientID}
		}
		if len(p.Scopes) == 0 {
			p.Scopes = DefaultScopes()
		}
		for j := range p.RoleBindings {
			if len(p.RoleBindings[j].Tenants) == 0 {
				p.RoleBindings[j].Tenants = []string{DefaultTenants}
			}
		}
	}
	if c.Retention == nil {
		c.Retention = new(Retention)
	}
	if c.Retention.Scans == nil {
		c.Retention.Scans = typesv1.NewDuration(0)
	}
	if c.Retention.Events == nil {
		c.Retention.Events = typesv1.NewDuration(0)
	}
	if c.Retention.Evidence == nil {
		c.Retention.Evidence = typesv1.NewDuration(0)
	}
}
