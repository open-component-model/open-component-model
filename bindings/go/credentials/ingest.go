package credentials

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	cfgRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// ingest processes the credential configuration by:
// 1. Canonicalizing the consumer entries and keeping each identity on its first entry
// 2. Extracting and processing direct credentials
// 3. Creating edges for plugin-based credentials
// 4. Processing repository configurations
//
// The function builds a graph where:
// - Nodes represent identities (both consumer and credential identities)
// - Edges represent relationships between identities
// - Direct credentials are stored on their respective identity nodes inside the vertex
// - Repository configurations are stored in the Graph for later use
//
// Consumer identities are registered in config order, and credential lookup takes the
// first entry that matches, so that order decides what a request resolves to.
func ingest(ctx context.Context, g *Graph, config *cfgRuntime.Config, repoTypeScheme *runtime.Scheme) error {
	consumers := canonicalConsumers(ctx, g, config)
	warnShadowedConsumers(ctx, consumers)

	remaining, err := processDirectCredentials(ctx, g, consumers)
	if err != nil {
		return fmt.Errorf("failed to process direct credentials: %w", err)
	}

	if err := processPluginBasedEdges(ctx, g, remaining); err != nil {
		return fmt.Errorf("failed to process edges based on plugins: %w", err)
	}

	if err := processRepositoryConfigurations(g, config, repoTypeScheme); err != nil {
		return fmt.Errorf("failed to process repository configurations: %w", err)
	}

	return nil
}

// consumerEntry is a consumer entry of the merged credential config with its identities
// canonicalized and reduced to the ones that no earlier entry configures.
type consumerEntry struct {
	identities []runtime.Identity
	cfgRuntime.Consumer
}

// canonicalConsumers canonicalizes the identities of all consumer entries, keeping the
// config order and each identity only on the first entry that configures it. Credential
// lookup takes the first matching entry, so a later entry for the same identity can
// never be selected. Dropping it instead of merging its credentials is what lets a
// configuration that loads later override an earlier one.
//
// An entry without credentials is left out before that: it would match requests and
// resolve to nothing, and it would take its identities away from a later entry that
// has credentials for them.
func canonicalConsumers(ctx context.Context, g *Graph, config *cfgRuntime.Config) []consumerEntry {
	seen := make(map[string]struct{}, len(config.Consumers))
	consumers := make([]consumerEntry, 0, len(config.Consumers))
	for _, consumer := range config.Consumers {
		if len(consumer.Credentials) == 0 {
			continue
		}
		entry := consumerEntry{Consumer: consumer}
		for _, identity := range consumer.Identities {
			identity = pathPrefixToPath(ctx, g.canonicalizeConsumerIdentity(identity))
			node := identity.String()
			if _, duplicate := seen[node]; duplicate {
				slog.DebugContext(ctx, "credential consumer identity is configured more than once; the first entry wins and the later entry is ignored for it",
					slog.String("identity", node))
				continue
			}
			seen[node] = struct{}{}
			entry.identities = append(entry.identities, identity)
		}
		consumers = append(consumers, entry)
	}
	return consumers
}

// warnShadowedConsumers logs a warning for each consumer identity that an earlier entry
// already matches. A lookup for that identity selects the earlier entry, because the
// first matching entry wins, so the later entry is never used for its own identity.
// This usually means a general entry comes before a specific one.
//
// The check matches the configured identities as they are written. It therefore reports
// the common case of a catch-all before a scoped entry, but not a legacy pathprefix,
// whose converted path is a glob alternative and not a lookup path by itself.
func warnShadowedConsumers(ctx context.Context, consumers []consumerEntry) {
	var earlier []runtime.Identity
	for _, consumer := range consumers {
		for _, identity := range consumer.identities {
			shadow := slices.IndexFunc(earlier, func(candidate runtime.Identity) bool {
				return identity.Match(candidate)
			})
			if shadow < 0 {
				continue
			}
			slog.WarnContext(ctx, "credential consumer identity is shadowed by an earlier entry and is never selected for its own identity; put more specific entries first",
				slog.String("identity", identity.String()), slog.String("shadowedBy", earlier[shadow].String()))
		}
		earlier = append(earlier, consumer.identities...)
	}
}

// processDirectCredentials handles the first phase of credential processing:
// 1. Extracts credentials resolvable without plugins (DirectCredentials or typed credentials known to the scheme)
// 2. Separates them from credentials requiring plugin-based resolution
// 3. Registers the identities of every entry in lookup order
// 4. Stores the resolved credentials as runtime.Typed on their identity nodes
// 5. Returns remaining consumers with plugin-based credentials
func processDirectCredentials(ctx context.Context, g *Graph, consumers []consumerEntry) ([]consumerEntry, error) {
	remaining := make([]consumerEntry, 0, len(consumers))

	for _, consumer := range consumers {
		resolved, unresolved, err := extractResolvable(ctx, g, consumer.Credentials)
		if err != nil {
			return nil, fmt.Errorf("extracting credentials for consumer identities %v failed: %w", consumer.Identities, err)
		}
		consumer.Credentials = unresolved

		for _, identity := range consumer.identities {
			node, err := g.addConsumer(identity)
			if err != nil {
				return nil, err
			}
			if resolved != nil {
				g.setCredentials(node, resolved)
			}
		}

		if len(unresolved) > 0 {
			remaining = append(remaining, consumer)
		}
	}

	return remaining, nil
}

// processPluginBasedEdges handles the second phase of credential processing:
// For each consumer identity that has plugin-based credentials, call processConsumerCredential.
// processDirectCredentials has already registered those identities.
func processPluginBasedEdges(ctx context.Context, g *Graph, consumers []consumerEntry) error {
	for _, consumer := range consumers {
		for _, identity := range consumer.identities {
			node := identity.String()
			for _, credential := range consumer.Credentials {
				if err := processConsumerCredential(ctx, g, credential, node, identity); err != nil {
					return fmt.Errorf("failed to process consumer credential: %w", err)
				}
			}
		}
	}
	return nil
}

// processConsumerCredential handles the processing of a single consumer credential:
// 1. Retrieves the appropriate plugin for the credential type
// 2. Resolves the consumer identity for the credential
// 3. Adds the credential identity as a node in the graph
// 4. Creates an edge from the consumer identity to the credential identity
func processConsumerCredential(ctx context.Context, g *Graph, credential runtime.Typed, node string, identity runtime.Identity) error {
	plugin, err := g.credentialPluginProvider.GetCredentialPlugin(ctx, credential)
	if err != nil {
		return fmt.Errorf("getting credential plugin failed: %w", err)
	}
	credentialIdentity, err := plugin.GetConsumerIdentity(ctx, credential)
	if err != nil {
		return fmt.Errorf("could not get consumer identity for credential of type %q: %w", credential.GetType(), err)
	}
	if err := g.addIdentity(credentialIdentity); err != nil {
		return fmt.Errorf("could not add identity for credential of type %q to graph: %w", credential.GetType(), err)
	}

	credentialNode := credentialIdentity.String()
	if err := g.addEdge(node, credentialNode, map[string]any{
		"kind": "resolution-relevant",
	}); err != nil {
		return fmt.Errorf("could not add edge from consumer identity %q to credential identity %q: %w", identity, credentialIdentity, err)
	}
	return nil
}

// processRepositoryConfigurations handles the final phase of credential processing:
// For each repository configuration:
// 1. Creates a new typed object based on the repository type
// 2. Converts the repository configuration to the typed object
// 3. Stores the typed object in the graph's repository configurations
//
// This phase ensures that repository-specific configurations are properly
// stored and can be accessed when needed.
func processRepositoryConfigurations(g *Graph, config *cfgRuntime.Config, repoTypeScheme *runtime.Scheme) error {
	for _, repository := range config.Repositories {
		repository := repository.Repository
		typed, err := repoTypeScheme.NewObject(repository.GetType())
		if err != nil {
			return fmt.Errorf("could not create new object of type %q: %w", repository.GetType(), err)
		}
		if err := repoTypeScheme.Convert(repository, typed); err != nil {
			return fmt.Errorf("could not convert repository to typed object: %w", err)
		}
		g.repositoryConfigurationsMu.Lock()
		g.repositoryConfigurations = append(g.repositoryConfigurations, typed)
		g.repositoryConfigurationsMu.Unlock()
	}
	return nil
}

// extractResolvable separates credentials into two groups:
//  1. Credentials resolvable without plugins — either typed credentials known to the CredentialTypeScheme,
//     or DirectCredentials (Credentials/v1). Returns the first successfully resolved typed credential.
//  2. Remaining credentials that require plugin-based resolution.
func extractResolvable(ctx context.Context, g *Graph, creds []runtime.Typed) (runtime.Typed, []runtime.Typed, error) {
	var resolved runtime.Typed
	var mergedDirect *v1.DirectCredentials
	var remaining []runtime.Typed

	for _, cred := range creds {
		if cred.GetType().IsEmpty() {
			return nil, nil, fmt.Errorf("credential type is empty")
		}

		// Try the credential type scheme first (e.g. HelmCredentials/v1, OCICredentials/v1).
		// Only attempt deserialization for types explicitly registered in the scheme.
		// Schemes configured with WithAllowUnknown would otherwise round-trip any type
		// as *runtime.Raw, making unregistered credentials look "resolved" and preventing
		// plugin edge creation.
		if credScheme := g.credentialTypeScheme(); credScheme != nil && credScheme.IsRegistered(cred.GetType()) {
			typed, err := credScheme.NewObject(cred.GetType())
			if err != nil {
				return nil, nil, fmt.Errorf("cannot create credential of registered type %q: %w", cred.GetType(), err)
			}
			// Decode user-authored credential configuration strictly:
			// typos fail loudly instead of silently being dropped
			if err := runtime.DecodeStrict(cred, typed); err != nil {
				return nil, nil, fmt.Errorf("credential of type %q is invalid: %w", cred.GetType(), err)
			}
			// Credential types with structural rules are validated here so that a
			// credential without usable authentication material fails at ingest time.
			if v, ok := typed.(runtime.Validatable); ok {
				if err := v.Validate(); err != nil {
					return nil, nil, fmt.Errorf("credential of type %q is invalid: %w", cred.GetType(), err)
				}
			}
			if resolved == nil {
				resolved = typed
			} else {
				// Already have a resolved typed credential — pass additional ones
				// to plugin-based resolution to avoid silent loss.
				remaining = append(remaining, cred)
			}
			continue
		}

		// Try DirectCredentials (Credentials/v1 and its aliases).
		// Accumulate into mergedDirect; they are only used as a fallback
		// when no concrete typed credential was resolved.
		var direct v1.DirectCredentials
		if err := scheme.Convert(cred, &direct); err == nil {
			if mergedDirect == nil {
				mergedDirect = &v1.DirectCredentials{
					Type:       direct.Type,
					Properties: make(map[string]string, len(direct.Properties)),
				}
				maps.Copy(mergedDirect.Properties, direct.Properties)
			} else {
				maps.Copy(mergedDirect.Properties, direct.Properties)
			}
			continue
		}

		// Unknown type — pass to plugin-based resolution.
		remaining = append(remaining, cred)
	}

	// Typed credentials take priority; use merged DirectCredentials only as fallback.
	if resolved == nil && mergedDirect != nil {
		resolved = mergedDirect
	}

	return resolved, remaining, nil
}
