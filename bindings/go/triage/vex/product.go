package vex

import (
	"net/url"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/scan"
)

// Types of package URL this package knows.
const (
	// purlTypeOCI is the type of the package URL of an OCI artifact; its version is the
	// digest of the artifact.
	purlTypeOCI = "oci"
	// purlTypeGeneric is the type of a package URL for what fits no other type.
	purlTypeGeneric = "generic"
	// purlChecksum is the qualifier of a package URL that holds checksums of the
	// package, as "<algorithm>:<hex>" separated by ",".
	purlChecksum = "checksum"
)

// ociResourceTypes are the types of the resources whose artifact is an OCI artifact.
var ociResourceTypes = []string{"ociImage", "ociArtifact"}

// ProductID returns the package URL a resource is named by as the product of a VEX
// statement, and as the artifact in the other documents written about it:
//
//   - "pkg:oci/<name>@<digest>" for a resource of type ociImage or ociArtifact whose
//     digest is known. The name is the name of the resource: the repository the
//     artifact is in is not part of what identifies a usage.
//   - "pkg:generic/<name>@<version>?checksum=<digest>" for any other resource, without
//     the qualifier when the digest is not known.
//
// The name is all that is taken from the usage. A product is the artifact: two usages of
// one artifact are one product.
func ProductID(r scan.Resource) string {
	if r.Digest != "" && slices.Contains(ociResourceTypes, r.Type) {
		return "pkg:" + purlTypeOCI + "/" + escapePURL(strings.ToLower(r.Name)) + "@" + escapePURL(r.Digest)
	}
	id := "pkg:" + purlTypeGeneric + "/" + escapePURL(r.Name)
	if r.Version != "" {
		id += "@" + escapePURL(r.Version)
	}
	if r.Digest != "" {
		id += "?" + purlChecksum + "=" + r.Digest
	}
	return id
}

// ProductFor returns the product a resource is in a VEX statement: named by ProductID,
// with the digest of the artifact as its hash when it is a SHA-256 or SHA-512 digest.
func ProductFor(r scan.Resource) Product {
	id := ProductID(r)
	product := Product{Component: Component{ID: id, Identifiers: map[string]string{IdentifierPURL: id}}}
	if name, value, ok := hashOf(r.Digest); ok {
		product.Hashes = map[string]string{name: value}
	}
	return product
}

// hashOf splits a digest "<algorithm>:<hex>" into the name OpenVEX has for the algorithm
// and the hash.
func hashOf(digest string) (name, value string, ok bool) {
	algorithm, value, found := strings.Cut(digest, ":")
	if !found || value == "" {
		return "", "", false
	}
	switch algorithm {
	case "sha256":
		return HashSHA256, value, true
	case "sha512":
		return HashSHA512, value, true
	default:
		return "", "", false
	}
}

// digestOf is the reverse of hashOf.
func digestOf(name, value string) (string, bool) {
	switch name {
	case HashSHA256:
		return "sha256:" + strings.ToLower(value), true
	case HashSHA512:
		return "sha512:" + strings.ToLower(value), true
	default:
		return "", false
	}
}

// PackageComponent returns the component a package is as the subcomponent of a product:
// named by its package URL or, for a package without one, by the generic package URL
// "pkg:generic/<name>@<version>". Reading takes a generic package URL for exactly that:
// a package that is known by its name (see Document.Rescorings).
func PackageComponent(name, version, purl string) Component {
	if purl == "" {
		purl = "pkg:" + purlTypeGeneric + "/" + escapePURL(name)
		if version != "" {
			purl += "@" + escapePURL(version)
		}
	}
	return Component{ID: purl, Identifiers: map[string]string{IdentifierPURL: purl}}
}

// purl is what is read of a package URL.
type purl struct {
	// base is the package URL without version, qualifiers and subpath.
	base string
	// kind is the type of the package URL.
	kind string
	// name and version are decoded.
	name, version string
	qualifiers    map[string]string
}

// purlOf returns the package URL of a component: its purl identifier, else its id when
// that is one. "" when it has none.
func purlOf(c *Component) string {
	if id := c.Identifiers[IdentifierPURL]; id != "" {
		return id
	}
	if strings.HasPrefix(c.ID, "pkg:") {
		return c.ID
	}
	return ""
}

// parsePURL reads a package URL. It reports false for what is none.
func parsePURL(s string) (purl, bool) {
	rest, ok := strings.CutPrefix(s, "pkg:")
	if !ok {
		return purl{}, false
	}
	rest = strings.TrimLeft(rest, "/")
	rest, _, _ = strings.Cut(rest, "#")
	rest, query, _ := strings.Cut(rest, "?")
	var parsed purl
	// An "@" in a namespace or a name is percent-encoded; one that is written out
	// behind the last "/" starts the version.
	if at := strings.LastIndexByte(rest, '@'); at > strings.LastIndexByte(rest, '/') {
		parsed.version = unescapePURL(rest[at+1:])
		rest = rest[:at]
	}
	kind, path, ok := strings.Cut(rest, "/")
	if !ok || kind == "" || path == "" {
		return purl{}, false
	}
	parsed.kind = strings.ToLower(kind)
	parsed.base = "pkg:" + rest
	parsed.name = unescapePURL(path[strings.LastIndexByte(path, '/')+1:])
	if parsed.name == "" {
		return purl{}, false
	}
	for pair := range strings.SplitSeq(query, "&") {
		if key, value, ok := strings.Cut(pair, "="); ok && key != "" {
			if parsed.qualifiers == nil {
				parsed.qualifiers = map[string]string{}
			}
			parsed.qualifiers[strings.ToLower(key)] = unescapePURL(value)
		}
	}
	return parsed, true
}

// escapePURL percent-encodes a segment of a package URL: everything but letters, digits
// and ".", "-", "_", "~".
func escapePURL(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_', c == '~':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

// unescapePURL decodes a percent-encoded segment; what cannot be decoded is taken as it
// is written.
func unescapePURL(s string) string {
	decoded, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return decoded
}

// digests returns the digests a component is identified by, as "<algorithm>:<hex>":
// its hashes, the version of an OCI package URL and the checksums of any package URL.
func (c *Component) digests() []string {
	var all []string
	for name, value := range c.Hashes {
		if digest, ok := digestOf(name, value); ok {
			all = append(all, digest)
		}
	}
	if parsed, ok := parsePURL(purlOf(c)); ok {
		if parsed.kind == purlTypeOCI && strings.Contains(parsed.version, ":") {
			all = append(all, strings.ToLower(parsed.version))
		}
		for checksum := range strings.SplitSeq(parsed.qualifiers[purlChecksum], ",") {
			if checksum != "" {
				all = append(all, strings.ToLower(checksum))
			}
		}
	}
	return all
}

// Matches reports whether the product is the artifact of the resource r: one of the
// digests it is identified by is the digest of r, or it is named as ProductID names r.
// A name alone, of an image for example, matches nothing: the same name is given to
// many artifacts.
func (p *Product) Matches(r scan.Resource) bool {
	if r.Digest != "" && slices.Contains(p.digests(), strings.ToLower(r.Digest)) {
		return true
	}
	id := ProductID(r)
	return p.ID == id || p.Identifiers[IdentifierPURL] == id
}

// namesArtifact reports whether the product is an artifact packages are found in, as
// opposed to a package itself: it has parts or hashes, or its package URL is the one of
// an OCI artifact or carries a checksum, or it is identified by something that is no
// package URL at all.
func (p *Product) namesArtifact() bool {
	if len(p.Subcomponents) > 0 || len(p.Hashes) > 0 {
		return true
	}
	parsed, ok := parsePURL(purlOf(&p.Component))
	if !ok {
		return true
	}
	return parsed.kind == purlTypeOCI || parsed.qualifiers[purlChecksum] != ""
}
