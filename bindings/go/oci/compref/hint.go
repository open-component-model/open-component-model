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
// returns the suggested "<host>/<base>//<component>" reference, or "" when no
// suggestion applies. A reference that already has "//" yields "".
func ComponentHint(reference string) string {
	ref := reference
	// Strip only a leading "<type>::". A "::" after a "/" or "[" belongs to the
	// host or path, for example the IPv6 host "[::1]:5000".
	if before, after, found := strings.Cut(ref, typeSeparator); found && !strings.ContainsAny(before, "/[") {
		ref = after
	}
	for _, scheme := range []string{"https://", "http://", "oci://"} {
		ref = strings.TrimPrefix(ref, scheme)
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
			base := strings.Join(segments[:i], "/")
			component := strings.Join(segments[i:], "/")
			return base + "//" + component
		}
	}
	return ""
}
