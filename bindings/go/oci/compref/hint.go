package compref

import "strings"

// typeSeparator separates an optional repository type from the location, as in
// "oci::ghcr.io/org".
const typeSeparator = "::"

// ComponentHint suggests a component reference when a repository reference very
// likely meant one. Callers use it to explain a repository reference that
// found no components. A repository reference whose path has a segment that looks
// like a component name (it contains a ".", for example "ocm.software/cli")
// usually needs a "//" to separate the repository from the component. It
// returns the suggested "[<type>::][<scheme>]<host>/<base>//<component>"
// reference, or "" when no suggestion applies. The type prefix and the scheme
// are kept, because without them Parse can infer a different repository type.
// A reference that already has "//" yields "".
func ComponentHint(reference string) string {
	var prefix string
	ref := reference
	// Split off only a leading "<type>::". A "::" after a "/" or "[" belongs to
	// the host or path, for example the IPv6 host "[::1]:5000".
	if before, after, found := strings.Cut(ref, typeSeparator); found && !strings.ContainsAny(before, "/[") {
		prefix, ref = before+typeSeparator, after
	}
	for _, scheme := range []string{"https://", "http://", "oci://"} {
		if after, found := strings.CutPrefix(ref, scheme); found {
			prefix, ref = prefix+scheme, after
			break
		}
	}
	if strings.Contains(ref, "//") {
		return ""
	}

	segments := strings.Split(ref, "/")
	if len(segments) < 3 {
		return ""
	}
	// Skip the host (segment 0, which also contains dots) and look for the
	// first path segment that looks like a component name.
	for i := 1; i < len(segments); i++ {
		if strings.Contains(segments[i], ".") {
			component := strings.Join(segments[i:], "/")
			candidate := prefix + strings.Join(segments[:i], "/") + "//" + component
			// Suggest only a reference that Parse accepts with the same component.
			// For example, Parse splits ".../component-descriptors/foo//x.y/z" at
			// the descriptor prefix and rejects it.
			if parsed, err := Parse(candidate); err != nil || parsed.Component != component {
				return ""
			}
			return candidate
		}
	}
	return ""
}

// RepositoryHint suggests the parent repository when a reference ends in a
// component separator with no component after it, for example "ghcr.io/org//"
// or "ghcr.io/org/component-descriptors/". It also covers
// "ghcr.io/org/component-descriptors" without the trailing "/": that parses as
// a sub-path, but users who type it mean the repository that holds the
// component descriptors. A version or digest suffix is ignored, and a type
// prefix or scheme is kept. It returns "" when no suggestion applies.
func RepositoryHint(reference string) string {
	ref := reference
	// Ignore a trailing digest and version, as Parse does: they count only when no
	// "/" follows them, so a port ("host:5000/...") is kept.
	if idx := strings.LastIndex(ref, "@"); idx != -1 && !strings.Contains(ref[idx:], "/") {
		ref = ref[:idx]
	}
	if idx := strings.LastIndex(ref, ":"); idx != -1 && !strings.Contains(ref[idx:], "/") {
		ref = ref[:idx]
	}

	var parent string
	for _, suffix := range []string{"/" + DefaultPrefix + "/", "/" + DefaultPrefix, "//"} {
		if before, found := strings.CutSuffix(ref, suffix); found {
			parent = before
			break
		}
	}
	// Do not suggest a bare type prefix or scheme ("ctf::", "https:").
	location := parent
	if before, after, found := strings.Cut(location, typeSeparator); found && !strings.ContainsAny(before, "/[") {
		location = after
	}
	if location == "" || strings.HasSuffix(location, ":") || strings.HasSuffix(location, "/") {
		return ""
	}
	return parent
}
