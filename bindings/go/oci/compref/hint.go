package compref

import "strings"

// typeSeparator separates an optional repository type from the location, as in
// "oci::ghcr.io/org".
const typeSeparator = "::"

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
