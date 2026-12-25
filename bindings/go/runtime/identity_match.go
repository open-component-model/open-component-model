package runtime

import (
	"cmp"
	"maps"
	"strings"

	"github.com/gobwas/glob"
)

// IdentityMatchingChainFn is a function that takes two identities and returns if they match.
// It is expected that the function can modify the identities in place.
// If a comparison is absolute, the function can choose to delete attributes.
// This has an effect of following ChainableIdentityMatcher's if used in a chain with Identity.Match.
type IdentityMatchingChainFn func(Identity, Identity) bool

type ChainableIdentityMatcher interface {
	Match(Identity, Identity) bool
}

// Match delegates to the IdentityMatchingChainFn.
func (f IdentityMatchingChainFn) Match(a, b Identity) bool {
	return f(a, b)
}

// IdentityMatchesPath returns true if the identity a matches the subpath of the identity b.
// If the path attribute is not set in either identity, it returns true.
// If the path attribute is set in both identities,
// it returns true if the path attribute of b, as a glob pattern, matches the path attribute of a.
// Surrounding slashes are ignored on both sides, so "org", "org/" and "/org/" are the same path,
// and a pattern of "/" is the root path and matches everything like an empty one.
// "*" matches within a single path segment and "**" matches across segments.
// For more information, check github.com/gobwas/glob with "/" as separator.
// IdentityMatchesPath deletes the path attribute from both identities, because it is expected
// that it is used in a chain with Identity.Match and the authority decision of the path attribute.
//
// see IdentityMatchingChainFn and Identity.Match for more information.
func IdentityMatchesPath(i, o Identity) bool {
	ip, iok := i[IdentityAttributePath]
	delete(i, IdentityAttributePath)
	op, ook := o[IdentityAttributePath]
	delete(o, IdentityAttributePath)
	ip, op = strings.Trim(ip, "/"), trimPatternSlashes(op)
	if !iok && !ook || (ip == "" && op == "") || op == "" {
		return true
	}
	pattern, err := glob.Compile(negateClassesAsGlob(op), '/')
	if err != nil {
		return false
	}
	return pattern.Match(ip)
}

// trimPatternSlashes trims surrounding slashes from a glob pattern. An escaped slash
// (`\/`) is a literal slash and is trimmed together with its backslash, so the pattern
// never ends in a dangling escape; an escaped backslash before a slash (`\\/`) is kept.
func trimPatternSlashes(pattern string) string {
	for strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, `\/`) {
		pattern = pattern[strings.IndexByte(pattern, '/')+1:]
	}
	for strings.HasSuffix(pattern, "/") {
		backslashes := 0
		for i := len(pattern) - 2; i >= 0 && pattern[i] == '\\'; i-- {
			backslashes++
		}
		pattern = pattern[:len(pattern)-1-backslashes%2]
	}
	return pattern
}

// negateClassesAsGlob rewrites the path.Match class negation "[^" to "[!", which
// gobwas/glob reads as a literal "^" and would otherwise invert the class.
func negateClassesAsGlob(pattern string) string {
	var b strings.Builder
	b.Grow(len(pattern))
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		b.WriteByte(c)
		switch {
		case c == '\\' && i+1 < len(pattern):
			i++
			b.WriteByte(pattern[i])
		case c == '[' && i+1 < len(pattern) && pattern[i+1] == '^':
			i++
			b.WriteByte('!')
		}
	}
	return b.String()
}

// IdentityMatchesURL returns true if the URL components of two identities match,
// applying default port mapping based on scheme.
// - HTTPS defaults to port 443 if not explicitly set
// - HTTP defaults to port 80 if not explicitly set
// When neither side carries a scheme, a well-known port on the first identity
// (i, the request/lookup side) supplies the scheme used for this port defaulting
// (443 implies https, 80 implies http). This lets an identity that names an
// explicit standard port but no scheme (for example a "host:443" OCI reference)
// collapse against an entry that omits the port, the same way an explicit https
// scheme already does. The inference is one-directional on purpose: it ignores
// the o-side port, so a port-less identity never collapses onto a port-scoped
// entry. That keeps the match asymmetric and avoids making a hostname-only entry
// and the same host with port 443/80 match each other both ways (the credential
// DAG would reject that as a cycle and refuse to load the config). A non-standard
// port yields no inference, so it still has to be configured explicitly. The
// inferred scheme is used only for defaulting, never to override or conflict
// with an explicit scheme, so an explicit non-http(s) scheme on a standard port
// (for example ssh on 443) keeps matching.
// Allows identities differing only in explicit vs implicit ports to match.
// Deletes the URL attributes (scheme, hostname, port) from both identities
// after comparison, as it is expected to be used in a chain with Identity.Match.
//
// see IdentityMatchingChainFn and Identity.Match for more information.
func IdentityMatchesURL(i, o Identity) bool {
	iScheme, oScheme := normalizeScheme(i[IdentityAttributeScheme]), normalizeScheme(o[IdentityAttributeScheme])
	iHost, oHost := i[IdentityAttributeHostname], o[IdentityAttributeHostname]
	iPort, oPort := i[IdentityAttributePort], o[IdentityAttributePort]

	for _, m := range []Identity{i, o} {
		delete(m, IdentityAttributeScheme)
		delete(m, IdentityAttributeHostname)
		delete(m, IdentityAttributePort)
	}

	// Scheme: fail only if both non-empty and different (after normalization)
	if iScheme != "" && oScheme != "" && iScheme != oScheme {
		return false
	}
	if iHost != oHost {
		return false
	}

	// Use effective scheme for port defaulting: prefer an explicit scheme from
	// either side, otherwise derive it from the request-side (i) port so that a
	// scheme-less "host:443" lookup collapses to the https default like an
	// explicit https scheme does. Inference is intentionally one-directional: it
	// does not use the o-side port, so a port-less identity never collapses onto
	// a port-scoped entry. A symmetric inference would make a hostname-only entry
	// and the same host with port 443/80 match each other both ways, which the
	// credential DAG rejects as a cycle and would stop such configs from loading.
	effectiveScheme := cmp.Or(iScheme, oScheme, schemeForPort(iPort))

	defaultPort := func(s, p string) string {
		if p != "" {
			return p
		}
		if s == "https" {
			return "443"
		}
		if s == "http" {
			return "80"
		}
		return ""
	}

	return defaultPort(effectiveScheme, iPort) == defaultPort(effectiveScheme, oPort)
}

// normalizeScheme maps OCI-specific scheme aliases to their standard equivalents.
// The "oci" scheme is functionally equivalent to "https".
func normalizeScheme(scheme string) string {
	if scheme == "oci" {
		return "https"
	}
	return scheme
}

// schemeForPort infers the URL scheme from a well-known port: 443 implies https,
// 80 implies http. Any other port (or none) yields the empty scheme. It is used
// only to pick the scheme for default-port collapsing, never for scheme conflict
// detection.
func schemeForPort(port string) string {
	switch port {
	case "443":
		return "https"
	case "80":
		return "http"
	}
	return ""
}

// IdentityEqual is an equality IdentityMatchingChainFn. see Identity.Equal for more information
func IdentityEqual(a Identity, b Identity) bool {
	del := func(s string, s2 string) bool {
		return true
	}
	defer func() {
		maps.DeleteFunc(a, del)
		maps.DeleteFunc(b, del)
	}()
	return a.Equal(b)
}

// IdentitySubset is a ChainableIdentityMatcher that checks if the identity sub is a subset of the identity base.
// It is useful to check if an identity is a subset of another identity, and thus can be considered
// an IdentityEqual matcher on a subset of the identity.
//
// Note that giving an empty subset will always return true, as an empty identity is a subset of any identity.
func IdentitySubset(sub Identity, base Identity) bool {
	if len(sub) > len(base) {
		return false
	}
	for candidateKey, candidateValue := range sub {
		valueInBase, found := base[candidateKey]
		mismatch := !found || valueInBase != candidateValue
		if mismatch {
			return false
		}
	}
	return true
}

// Match returns true if the identity a matches the identity b.
// It uses the provided Matchers to determine the match.
// If no Matchers are provided, it uses IdentityMatchesPath, IdentityMatchesURL, and IdentityEqual in order.
// If any matcher returns false, it returns false.
func (i Identity) Match(o Identity, matchers ...ChainableIdentityMatcher) bool {
	if len(matchers) == 0 {
		return i.Match(o, MatchAll(
			IdentityMatchingChainFn(IdentityMatchesPath),
			IdentityMatchingChainFn(IdentityMatchesURL),
			IdentityMatchingChainFn(IdentityEqual),
		))
	}

	ci, co := maps.Clone(i), maps.Clone(o)
	for _, matcher := range matchers {
		if matcher.Match(ci, co) {
			return true
		}
	}

	return false
}

// MatchAll is a convenience function that creates an AndMatcher that matches all provided matchers.
// In other words, it returns true if all given ChainableIdentityMatcher.Match return true.
func MatchAll(matchers ...ChainableIdentityMatcher) ChainableIdentityMatcher {
	return &AndMatcher{Matchers: matchers}
}

// AndMatcher is a matcher that matches if all provided matchers match.
type AndMatcher struct {
	Matchers []ChainableIdentityMatcher
}

// Match returns true if all matchers match.
func (a *AndMatcher) Match(i, o Identity) bool {
	for _, matcher := range a.Matchers {
		if !matcher.Match(i, o) {
			return false
		}
	}
	return true
}
