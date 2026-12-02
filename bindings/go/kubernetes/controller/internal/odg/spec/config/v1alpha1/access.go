package v1alpha1

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// AllRepositories is the location pattern that allows everything.
const AllRepositories = "*"

// The limits of a host name.
const (
	maxHostLength  = 253
	maxLabelLength = 63
)

// expressionCharacters are refused in the path of a location pattern: a path is a
// prefix, and who writes one of these means a wildcard or a regular expression.
const expressionCharacters = "*?[]{}()|^$"

// Location says where something is read from: the host, the port and the path of an OCM
// repository or of the access of a resource. It is what the repositories of a Tenant are
// matched against.
//
// A Location only comes from ParseLocation and LocationOfURL, and is therefore always in
// its one spelling:
//
//   - The host is in lower case and without a trailing dot. It consists of labels of
//     letters, digits, "-" and "_"; a host whose last label is a number is an IPv4
//     address in dotted decimals, and an IPv6 address is in its canonical text form.
//     Other characters (an internationalised name that is not in its "xn--" form, a
//     user in front of the host, a zone of an IPv6 address) are refused.
//   - The port is empty for the default port of the scheme that is read with, else a
//     decimal number between 1 and 65535 without leading zeros.
//   - The path has no slash at its start or end. A segment that is empty, "." or ".."
//     (also with parameters after a ";", as "..;x"), or that contains a backslash or
//     a control character, is refused, and so is one that would be any of this, or
//     would contain a slash, once percent-decoded: what a path means after a server
//     normalised it is not known here.
//
// The zero Location is no location at all: only an unrestricted tenant may read it.
type Location struct {
	host, port, path string
}

// Host returns the host: a name in lower case, or an IP address (IPv6 without brackets).
func (l Location) Host() string { return l.host }

// Port returns the port, which is empty for the default port of the scheme.
func (l Location) Port() string { return l.port }

// Path returns the path without a slash at its start or end; empty for the host as a
// whole.
func (l Location) Path() string { return l.path }

// IsZero reports whether the location names nothing.
func (l Location) IsZero() bool { return l == Location{} }

// String returns the location as "host[:port][/path]", which ParseLocation reads back.
func (l Location) String() string {
	if l.IsZero() {
		return ""
	}
	var b strings.Builder
	b.Grow(len(l.host) + len(l.port) + len(l.path) + 4)
	if strings.IndexByte(l.host, ':') >= 0 {
		b.WriteByte('[')
		b.WriteString(l.host)
		b.WriteByte(']')
	} else {
		b.WriteString(l.host)
	}
	if l.port != "" {
		b.WriteByte(':')
		b.WriteString(l.port)
	}
	if l.path != "" {
		b.WriteByte('/')
		b.WriteString(l.path)
	}
	return b.String()
}

// ParseLocation reads a location written as "host[:port][/path]", without a scheme: the
// way an OCI reference names a registry and a repository ("ghcr.io/acme/app", without
// tag and digest). An IPv6 address is written in brackets.
//
// Such a location is read with https: the port 443 is the same as none. The path is
// taken as it is written, nothing in it is decoded; one slash at its end is dropped.
func ParseLocation(s string) (Location, error) {
	location, _, err := parseLocation(s, false)
	if err != nil {
		return Location{}, fmt.Errorf("invalid location %q: %w", s, err)
	}
	return location, nil
}

// LocationOfURL returns the location a URL points to: its host, its port unless that is
// the default port of the scheme (80 for http, 443 for https and for a URL without
// scheme), and its path with every segment percent-decoded once. Query and fragment are
// no part of a location. A URL with a user, an opaque URL and a URL without a host
// (a file) have no location.
func LocationOfURL(u *url.URL) (Location, error) {
	if u == nil {
		return Location{}, errors.New("invalid location: there is no URL")
	}
	location, err := locationOfURL(u)
	if err != nil {
		return Location{}, fmt.Errorf("invalid location %q: %w", u.Redacted(), err)
	}
	return location, nil
}

func locationOfURL(u *url.URL) (Location, error) {
	switch {
	case u.Opaque != "":
		return Location{}, errors.New("the URL is opaque: it has no host")
	case u.User != nil:
		return Location{}, errors.New("the URL has a user")
	}
	var (
		location Location
		err      error
	)
	host := u.Hostname()
	if location.host, _, err = normaliseHost(host, strings.IndexByte(host, ':') >= 0, false); err != nil {
		return Location{}, err
	}
	if port := u.Port(); port != "" {
		defaultPort := "443"
		switch strings.ToLower(u.Scheme) {
		case "http":
			defaultPort = "80"
		case "https", "":
		default:
			defaultPort = ""
		}
		if location.port, err = normalisePort(port, defaultPort); err != nil {
			return Location{}, err
		}
	}
	escaped := strings.TrimSuffix(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if strings.IndexByte(escaped, '%') < 0 {
		if location.path, err = checkPath(escaped); err != nil {
			return Location{}, err
		}
		return location, nil
	}
	var path strings.Builder
	path.Grow(len(escaped))
	for segment := range strings.SplitSeq(escaped, "/") {
		var decoded string
		if decoded, err = url.PathUnescape(segment); err != nil {
			return Location{}, err
		}
		if err = checkSegment(decoded); err != nil {
			return Location{}, err
		}
		if path.Len() > 0 {
			path.WriteByte('/')
		}
		path.WriteString(decoded)
	}
	location.path = path.String()
	return location, nil
}

// parseLocation reads "host[:port][/path]". A pattern may have the wildcard label "*."
// in front of its host and has no "*" anywhere else.
func parseLocation(s string, pattern bool) (location Location, wildcard bool, err error) {
	switch {
	case s == "":
		return Location{}, false, errors.New("the host is missing")
	case !utf8.ValidString(s):
		return Location{}, false, errors.New("a location is valid UTF-8")
	case strings.Contains(s, "://"):
		return Location{}, false, errors.New(`a location is written without a scheme, as "host[:port][/path]"`)
	}
	authority, path, _ := strings.Cut(s, "/")
	host, port, hasPort, ipv6, err := splitAuthority(authority)
	if err != nil {
		return Location{}, false, err
	}
	if location.host, wildcard, err = normaliseHost(host, ipv6, pattern); err != nil {
		return Location{}, false, err
	}
	if hasPort {
		if location.port, err = normalisePort(port, "443"); err != nil {
			return Location{}, false, err
		}
	}
	if location.path, err = checkPath(strings.TrimSuffix(path, "/")); err != nil {
		return Location{}, false, err
	}
	if pattern && strings.ContainsAny(location.path, expressionCharacters) {
		return Location{}, false, fmt.Errorf(`a path is a prefix without wildcards and expressions (none of %s): "ghcr.io/acme" allows "ghcr.io/acme/app"`, expressionCharacters)
	}
	return location, wildcard, nil
}

// splitAuthority splits "host", "host:port", "[ipv6]" and "[ipv6]:port".
func splitAuthority(authority string) (host, port string, hasPort, ipv6 bool, err error) {
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", "", false, false, errors.New(`the "]" after the IPv6 address is missing`)
		}
		host, rest := authority[1:end], authority[end+1:]
		switch {
		case rest == "":
			return host, "", false, true, nil
		case rest[0] != ':':
			return "", "", false, false, fmt.Errorf(`unexpected %q after the IPv6 address`, rest)
		}
		return host, rest[1:], true, true, nil
	}
	colon := strings.LastIndexByte(authority, ':')
	if colon < 0 {
		return authority, "", false, false, nil
	}
	host, port = authority[:colon], authority[colon+1:]
	if strings.IndexByte(host, ':') >= 0 {
		return "", "", false, false, errors.New("an IPv6 address is written in brackets")
	}
	return host, port, true, false, nil
}

// normaliseHost checks a host and returns its one spelling.
func normaliseHost(host string, ipv6, pattern bool) (normalised string, wildcard bool, err error) {
	if ipv6 {
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is6() || address.Zone() != "" {
			return "", false, fmt.Errorf("invalid IPv6 address %q", host)
		}
		return address.String(), false, nil
	}
	if pattern && strings.HasPrefix(host, "*.") {
		wildcard, host = true, host[2:]
	}
	host = strings.TrimSuffix(host, ".")
	switch {
	case host == "":
		return "", false, errors.New("the host is missing")
	case len(host) > maxHostLength:
		return "", false, fmt.Errorf("the host is longer than %d characters", maxHostLength)
	}
	last := ""
	for label := range strings.SplitSeq(host, ".") {
		if !isLabel(label) {
			return "", false, fmt.Errorf("invalid host %q: it consists of labels of 1 to %d letters, digits, '-' and '_', separated by dots", host, maxLabelLength)
		}
		last = label
	}
	host = strings.ToLower(host)
	if !isNumber(last) {
		return host, wildcard, nil
	}
	// As a browser does: a host that ends in a number is an IPv4 address, and nothing
	// that only some resolvers read as one ("127.1", "0x7f.0.0.1").
	address, err := netip.ParseAddr(host)
	switch {
	case wildcard:
		return "", false, fmt.Errorf(`invalid host "*.%s": a wildcard stands for a label of a name, not for a part of an IP address`, host)
	case err != nil || !address.Is4():
		return "", false, fmt.Errorf("invalid host %q: a host that ends in a number is an IPv4 address in dotted decimals", host)
	}
	return address.String(), false, nil
}

// isLabel reports whether s is a label of a host name.
func isLabel(s string) bool {
	if s == "" || len(s) > maxLabelLength {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// isNumber reports whether a label is a number the way an IPv4 address is written:
// decimal, or hexadecimal after "0x".
func isNumber(label string) bool {
	hex := len(label) >= 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X')
	if hex {
		label = label[2:]
	}
	for i := range len(label) {
		c := label[i]
		if (c < '0' || c > '9') && (!hex || ((c < 'a' || c > 'f') && (c < 'A' || c > 'F'))) {
			return false
		}
	}
	return true
}

// normalisePort checks a port and returns its one spelling: none for the default port.
func normalisePort(port, defaultPort string) (string, error) {
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 || port[0] < '1' || port[0] > '9' {
		return "", fmt.Errorf("invalid port %q: it is a number between 1 and 65535 without leading zeros", port)
	}
	if port == defaultPort {
		return "", nil
	}
	return port, nil
}

// checkPath checks a path without a slash at its start and end, and returns it.
func checkPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	for segment := range strings.SplitSeq(path, "/") {
		if err := checkSegment(segment); err != nil {
			return "", err
		}
	}
	return path, nil
}

// checkSegment refuses a segment of a path that could mean another place than it names:
// as it is, and as a server would see it that percent-decodes once more.
func checkSegment(segment string) error {
	if err := checkPlainSegment(segment); err != nil {
		return err
	}
	if strings.IndexByte(segment, '%') < 0 {
		return nil
	}
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		// No escape: the percent sign stands for itself.
		return nil
	}
	if err := checkPlainSegment(decoded); err != nil {
		return fmt.Errorf("the path has the segment %q: percent-decoded, %w", segment, err)
	}
	return nil
}

func checkPlainSegment(segment string) error {
	// Some servers take what follows a semicolon for parameters of the segment and
	// read "..;x" as "..".
	name, _, _ := strings.Cut(segment, ";")
	switch {
	case segment == "":
		return errors.New("the path has an empty segment")
	case name == "." || name == "..":
		return fmt.Errorf("the path has the segment %q", segment)
	case !utf8.ValidString(segment):
		return fmt.Errorf("the path has the segment %q, which is not valid UTF-8", segment)
	}
	for i := range len(segment) {
		if c := segment[i]; c == '/' || c == '\\' || c < 0x20 || c == 0x7f {
			return fmt.Errorf("the path has the segment %q with a slash, a backslash or a control character", segment)
		}
	}
	return nil
}

// repository is a compiled location pattern.
type repository struct {
	// wildcard says that the host of a location has exactly one label in front of the
	// host of the pattern.
	wildcard bool
	location Location
}

func (r *repository) matches(l Location) bool {
	if r.wildcard {
		label := len(l.host) - len(r.location.host) - 1
		if label < 1 || l.host[label] != '.' || l.host[label+1:] != r.location.host || strings.IndexByte(l.host[:label], '.') >= 0 {
			return false
		}
	} else if l.host != r.location.host {
		return false
	}
	if l.port != r.location.port {
		return false
	}
	prefix := r.location.path
	return prefix == "" || l.path == prefix ||
		(len(l.path) > len(prefix) && l.path[len(prefix)] == '/' && l.path[:len(prefix)] == prefix)
}

// tenantAccess is a compiled Tenant.
type tenantAccess struct {
	tenant       *regexp.Regexp
	everything   bool
	repositories []repository
}

func (t *Tenant) compile() (tenantAccess, error) {
	var (
		compiled tenantAccess
		errs     []error
		err      error
	)
	if compiled.tenant, err = CompilePattern(t.Pattern); err != nil {
		errs = append(errs, fmt.Errorf("invalid pattern %q: %w", t.Pattern, err))
	}
	if t.Repositories == nil {
		errs = append(errs, errors.New("repositories is required: it names what the tenants may read from, and [] allows nothing"))
	}
	compiled.repositories = make([]repository, 0, len(t.Repositories))
	for i, pattern := range t.Repositories {
		if pattern == AllRepositories {
			compiled.everything = true
			continue
		}
		location, wildcard, err := parseLocation(pattern, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("repositories[%d]: invalid location pattern %q: %w", i, pattern, err))
			continue
		}
		compiled.repositories = append(compiled.repositories, repository{wildcard: wildcard, location: location})
	}
	return compiled, errors.Join(errs...)
}

// Access says where the scan policies of a tenant may read from. It is the compiled
// form of the tenants of a configuration, made once by CompileAccess and safe for
// concurrent use.
//
// A nil Access restricts nobody, as a configuration without tenants.
type Access struct {
	tenants []tenantAccess
}

// CompileAccess compiles the tenants of a configuration. The error names every entry
// that is invalid by its index; Config.Validate reports the same.
func CompileAccess(tenants []Tenant) (*Access, error) {
	access := &Access{tenants: make([]tenantAccess, 0, len(tenants))}
	var errs []error
	for i := range tenants {
		compiled, err := tenants[i].compile()
		if err != nil {
			errs = append(errs, fmt.Errorf("tenants[%d]: %w", i, err))
			continue
		}
		access.tenants = append(access.tenants, compiled)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return access, nil
}

// Restricted reports whether there is anything the tenant may not read from: an entry
// matches the tenant, and none of the matching entries allows everything ("*").
//
// What has no location, as an archive on the disk of the service, is for unrestricted
// tenants only.
func (a *Access) Restricted(tenant string) bool {
	if a == nil {
		return false
	}
	restricted := false
	for i := range a.tenants {
		entry := &a.tenants[i]
		if !entry.tenant.MatchString(tenant) {
			continue
		}
		if entry.everything {
			return false
		}
		restricted = true
	}
	return restricted
}

// Allows reports whether the scan policies of the tenant may read from the location:
// the tenant is not restricted, or a repository of an entry that matches the tenant
// names the location or a place above it.
func (a *Access) Allows(tenant string, location Location) bool {
	if a == nil {
		return true
	}
	restricted := false
	for i := range a.tenants {
		entry := &a.tenants[i]
		if !entry.tenant.MatchString(tenant) {
			continue
		}
		if entry.everything {
			return true
		}
		restricted = true
		for j := range entry.repositories {
			if entry.repositories[j].matches(location) {
				return true
			}
		}
	}
	return !restricted
}
