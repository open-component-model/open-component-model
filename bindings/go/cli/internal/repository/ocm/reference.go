package ocm

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// typeSeparator separates an optional repository type from the location, as in
// "oci::ghcr.io/org".
const typeSeparator = "::"

// Reference is the parsed positional argument of `get cv` and `transfer cv`:
// either a component reference (repo//component[:version][@digest]) or a
// repository reference (repo), which addresses every component the repository
// holds. Only values returned by ParseComponentOrRepository without error are
// valid; the zero value is not.
type Reference struct {
	component  *compref.Ref
	repository runtime.Typed
}

// IsRepository reports whether the reference is a repository reference.
func (r Reference) IsRepository() bool { return r.repository != nil }

// Component returns the component reference, or nil for a repository reference.
func (r Reference) Component() *compref.Ref { return r.component }

// Repository returns the repository, or nil for a component reference.
func (r Reference) Repository() runtime.Typed { return r.repository }

// ParseComponentOrRepository parses input first as a component reference and,
// as a fallback, as a repository reference. Semver incompatibility is ignored,
// so non-semver component versions can be addressed. Input that contains a
// component separator ("//" or "/component-descriptors/") is never parsed as a
// repository reference. When input is neither, the returned error joins both
// parse failures.
func ParseComponentOrRepository(input string) (Reference, error) {
	ref, compErr := compref.Parse(input, compref.IgnoreSemverCompatibility())
	if compErr == nil {
		return Reference{component: ref}, nil
	}
	// A separator with no component after it is most likely a mistake (for
	// example an unset shell variable). Do not widen it to the whole repository.
	if errors.Is(compErr, compref.ErrMissingComponent) {
		err := fmt.Errorf("argument %q has no component after the separator: %w", input, compErr)
		if hint := repositoryHint(input); hint != "" {
			err = fmt.Errorf("%w; did you mean %q?", err, hint)
		}
		return Reference{}, err
	}
	// ParseRepository would accept the separator as part of an OCI sub-path, so
	// an invalid component (for example "repo//${NAME}/" with NAME unset) would
	// also select the whole repository.
	if hasComponentSeparator(input) {
		return Reference{}, fmt.Errorf("argument %q is not a valid component reference: %w", input, compErr)
	}
	repo, repoErr := compref.ParseRepository(input)
	if repoErr != nil {
		return Reference{}, fmt.Errorf("argument %q must be either a component reference or a repository reference: %w", input, errors.Join(compErr, repoErr))
	}
	return Reference{repository: repo}, nil
}

// hasComponentSeparator reports whether input, after an optional type prefix
// and URL scheme, contains "//" or "/component-descriptors/".
func hasComponentSeparator(input string) bool {
	location := input
	if _, after, found := strings.Cut(location, typeSeparator); found {
		location = after
	}
	// compref.Parse reads backslashes in a Windows absolute path as separators,
	// so "C:\archive\component-descriptors\.." must be caught here as well.
	if isWindowsAbsPath(location) {
		location = strings.ReplaceAll(location, `\`, "/")
	}
	if scheme, after, found := strings.Cut(location, "://"); found && scheme != "" && !strings.ContainsAny(scheme, `/\.`) {
		location = after
	}
	return strings.Contains(location, "//") || strings.Contains(location, "/"+compref.DefaultPrefix+"/")
}

// repositoryHint suggests the parent repository when a reference ends in a
// component separator with no component after it, for example "ghcr.io/org//"
// or "ghcr.io/org/component-descriptors/". A version or digest suffix is
// ignored, and a type prefix or scheme is kept. It returns "" when no
// suggestion applies.
func repositoryHint(reference string) string {
	ref := reference
	// Ignore a trailing digest and version, as compref.Parse does: they count only
	// when no "/" follows them, so a port ("host:5000/...") is kept.
	if idx := strings.LastIndex(ref, "@"); idx != -1 && !strings.Contains(ref[idx:], "/") {
		ref = ref[:idx]
	}
	if idx := strings.LastIndex(ref, ":"); idx != -1 && !strings.Contains(ref[idx:], "/") {
		ref = ref[:idx]
	}

	var parent string
	for _, suffix := range []string{"/" + compref.DefaultPrefix + "/", "//"} {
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

// isWindowsAbsPath matches the drive-letter check in compref.Parse.
func isWindowsAbsPath(s string) bool {
	return len(s) >= 3 && unicode.IsLetter(rune(s[0])) && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}
