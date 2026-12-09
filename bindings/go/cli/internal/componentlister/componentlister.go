// Package componentlister holds helpers shared by the CLI commands that list
// components from a repository.
package componentlister

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/oci/docker"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// List lists the component names contained in the repository, resolving
// credentials through the credential graph so registries that need login are
// reachable. The names are lexically sorted, so the output is deterministic
// and matches the CTF lister regardless of the registry's own catalog order.
func List(ctx context.Context, pm *manager.PluginManager, credGraph credentials.Resolver, repository runtime.Typed, reference string, opts ...Option) ([]string, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	creds, err := ResolveCredentials(ctx, pm, credGraph, repository)
	if err != nil {
		return nil, err
	}

	lister, err := pm.ComponentListerRegistry.GetComponentLister(ctx, repository, creds)
	if err != nil {
		return nil, fmt.Errorf("could not get component lister for repository %q: %w", reference, err)
	}

	var names []string
	if err := lister.ListComponents(ctx, "", func(page []string) error {
		names = append(names, page...)
		return nil
	}); err != nil {
		return nil, withComponentHint(fmt.Errorf("could not list components in repository %q: %w", reference, err), reference, o.hintCommand)
	}
	if len(names) == 0 {
		return nil, withComponentHint(fmt.Errorf("%w in repository %q", ErrNoComponentsFound, reference), reference, o.hintCommand)
	}

	slices.Sort(names)
	return names, nil
}

// Option configures List.
type Option func(*options)

type options struct {
	hintCommand string
}

// WithHintCommand makes the "did you mean" suggestion a complete command
// (for example `ocm get cv <component reference>`). Use it when the calling
// command does not accept the component reference itself.
func WithHintCommand(command string) Option {
	return func(o *options) { o.hintCommand = command }
}

// ErrNoComponentsFound reports that a repository reference holds no components.
var ErrNoComponentsFound = errors.New("no components found")

// withComponentHint adds a "did you mean" suggestion to an error that a
// repository reference very likely caused by missing the "//" before the
// component: the repository has no components, or the catalog scan found no
// match. When command is not empty, the suggestion is that command followed by
// the component reference.
func withComponentHint(err error, reference, command string) error {
	if !errors.Is(err, ErrNoComponentsFound) && !errors.Is(err, docker.ErrCatalogScanLimit) {
		return err
	}
	// A sub-path that ends in the descriptor path means its parent repository.
	// That reference works with the same command, so no command is prepended.
	if hint := compref.RepositoryHint(reference); hint != "" {
		return fmt.Errorf("%w; did you mean %q?", err, hint)
	}
	if hint := compref.ComponentHint(reference); hint != "" {
		if command != "" {
			hint = command + " " + hint
		}
		return fmt.Errorf("%w; did you mean %q?", err, hint)
	}
	return err
}

// ResolveCredentials resolves credentials for the component lister of the given
// repository through the credential graph.
//
// It returns nil credentials and no error when the repository needs none (the
// lister reports a nil consumer identity, as a CTF archive does) or when none
// are configured for the identity (ErrNotFound). A real failure, such as an
// invalid repository specification or a credential graph error, is returned to
// the caller so it is not mistaken for "no credentials".
func ResolveCredentials(ctx context.Context, pm *manager.PluginManager, credGraph credentials.Resolver, repository runtime.Typed) (runtime.Typed, error) {
	identity, err := pm.ComponentListerRegistry.GetComponentListerCredentialConsumerIdentity(ctx, repository)
	if err != nil {
		return nil, fmt.Errorf("could not determine credential consumer identity for repository %+v: %w", repository, err)
	}
	if identity == nil || credGraph == nil {
		return nil, nil
	}

	creds, err := credGraph.Resolve(ctx, identity)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolving credentials for repository %+v failed: %w", repository, err)
	}
	return creds, nil
}
