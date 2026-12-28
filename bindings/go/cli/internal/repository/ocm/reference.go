package ocm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"ocm.software/open-component-model/bindings/go/oci/compref"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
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

// ParseComponentReference parses a CLI component reference and checks its
// version against registry (nil: loose semver). A mismatch only warns: a
// reference addresses an existing version, so the repository decides whether
// it exists. Versions are enforced where they are created (add cv).
func ParseComponentReference(ctx context.Context, input string, registry *versioning.Registry, opts ...compref.Option) (*compref.Ref, error) {
	ref, err := compref.Parse(input, opts...)
	if err != nil {
		return nil, err
	}
	if err := ref.ValidateVersion(registry); err != nil {
		slog.WarnContext(ctx, err.Error()+"; continuing", "reference", input)
	}
	return ref, nil
}

// ParseComponentOrRepository parses input first as a component reference and,
// as a fallback, as a repository reference. The version of a component
// reference is checked against registry and only warns on a mismatch (see
// ParseComponentReference). An OCI reference whose
// path holds a component separator ("//" or "/component-descriptors/") is
// never parsed as a repository reference. When input is neither, the returned
// error joins both parse failures.
func ParseComponentOrRepository(ctx context.Context, input string, registry *versioning.Registry) (Reference, error) {
	ref, compErr := ParseComponentReference(ctx, input, registry)
	if compErr == nil {
		return Reference{component: ref}, nil
	}
	// A separator with no component or version after it is most likely a
	// mistake (for example an unset shell variable). Do not widen it to the
	// whole repository.
	if errors.Is(compErr, compref.ErrMissingComponent) {
		err := fmt.Errorf("argument %q has no component after the separator: %w", input, compErr)
		if hint := repositoryHint(input); hint != "" {
			err = fmt.Errorf("%w; did you mean %q?", err, hint)
		}
		return Reference{}, err
	}
	if errors.Is(compErr, compref.ErrEmptyVersion) {
		return Reference{}, fmt.Errorf("argument %q has no version after the separator: %w", input, compErr)
	}
	repo, repoErr := compref.ParseRepository(input)
	if repoErr != nil {
		return Reference{}, fmt.Errorf("argument %q must be either a component reference or a repository reference: %w", input, errors.Join(compErr, repoErr))
	}
	// An OCI repository path cannot hold a component separator, so the input was
	// meant as a component reference with an invalid component. CTF is not
	// checked: "//" is a valid file path there (for example "$TMPDIR/archive" on
	// macOS, where $TMPDIR ends in "/").
	if oci, ok := repo.(*ociv1.Repository); ok && hasComponentSeparator(oci.SubPath) {
		return Reference{}, fmt.Errorf("argument %q is not a valid component reference: %w", input, compErr)
	}
	return Reference{repository: repo}, nil
}

// hasComponentSeparator reports whether an OCI repository sub-path contains a
// component separator ("//" or "/component-descriptors/").
func hasComponentSeparator(subPath string) bool {
	return strings.Contains(subPath, "//") || strings.Contains("/"+subPath, "/"+compref.DefaultPrefix+"/")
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
