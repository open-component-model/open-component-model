package ocm

import (
	"errors"
	"fmt"

	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Reference is the parsed positional argument of `get cv` and `transfer cv`.
// Exactly one field is set: Component for a component reference
// (repo//component[:version][@digest]), or Repository for a repository
// reference (repo). A repository reference addresses every component the
// repository holds.
type Reference struct {
	Component  *compref.Ref
	Repository runtime.Typed
}

// IsRepository reports whether the reference is a repository reference.
func (r Reference) IsRepository() bool { return r.Component == nil }

// ParseComponentOrRepository parses input first as a component reference and,
// as a fallback, as a repository reference. Semver incompatibility is ignored,
// so non-semver component versions can be addressed. When input is neither, the
// returned error joins both parse failures.
func ParseComponentOrRepository(input string) (Reference, error) {
	ref, compErr := compref.Parse(input, compref.IgnoreSemverCompatibility())
	if compErr == nil {
		return Reference{Component: ref}, nil
	}
	// A separator with no component after it is most likely a mistake (for
	// example an unset shell variable). Do not widen it to the whole repository.
	if errors.Is(compErr, compref.ErrMissingComponent) {
		err := fmt.Errorf("argument %q has no component after the separator: %w", input, compErr)
		if hint := compref.RepositoryHint(input); hint != "" {
			err = fmt.Errorf("%w; did you mean %q?", err, hint)
		}
		return Reference{}, err
	}
	repo, repoErr := compref.ParseRepository(input)
	if repoErr != nil {
		return Reference{}, fmt.Errorf("argument %q must be either a component reference or a repository reference: %w", input, errors.Join(compErr, repoErr))
	}
	return Reference{Repository: repo}, nil
}
