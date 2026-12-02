package credentials

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	cfgRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// ingest processes the credential configuration by:
// 1. Extracting and processing direct credentials
// 2. Creating edges for plugin-based credentials
// 3. Processing repository configurations
//
// The function builds a graph where:
// - Nodes represent identities (both consumer and credential identities)
// - Edges represent relationships between identities
// - Direct credentials are stored on their respective identity nodes inside the vertex
// - Repository configurations are stored in the Graph for later use
func ingest(ctx context.Context, g *Graph, config *cfgRuntime.Config, repoTypeScheme *runtime.Scheme) error {
	consumers := orderConsumers(ctx, g, config)

	remaining, err := processDirectCredentials(ctx, g, consumers)
	if err != nil {
		return fmt.Errorf("failed to process direct credentials: %w", err)
	}

	if err := processPluginBasedEdges(ctx, g, remaining); err != nil {
		return fmt.Errorf("failed to process edges based on plugins: %w", err)
	}

	warnShadowedConsumers(ctx, g)

	if err := processRepositoryConfigurations(g, config, repoTypeScheme); err != nil {
		return fmt.Errorf("failed to process repository configurations: %w", err)
	}

	return nil
}

// orderedConsumer is a consumer entry with its position in the merged config and the
// canonical identities that this entry is the first to configure.
type orderedConsumer struct {
	index      int
	identities []runtime.Identity
	cfgRuntime.Consumer
}

// orderConsumers canonicalizes the identities of all consumer entries and keeps each
// identity only on the first entry that configures it. Credential lookup uses the first
// matching entry, so a later entry for the same identity can never be selected. It is
// dropped with a warning instead of being merged.
func orderConsumers(ctx context.Context, g *Graph, config *cfgRuntime.Config) []orderedConsumer {
	first := make(map[string]int)
	consumers := make([]orderedConsumer, 0, len(config.Consumers))
	for index, consumer := range config.Consumers {
		ordered := orderedConsumer{index: index, Consumer: consumer}
		for _, identity := range consumer.Identities {
			identity = pathPrefixToPath(ctx, g.canonicalizeConsumerIdentity(identity))
			node := identity.String()
			if firstIndex, seen := first[node]; seen {
				if firstIndex != index {
					slog.WarnContext(ctx, "credential consumer identity is configured more than once; the first entry wins and the later entry is ignored",
						slog.String("identity", node), slog.Int("first", firstIndex), slog.Int("ignored", index))
				}
				continue
			}
			first[node] = index
			ordered.identities = append(ordered.identities, identity)
		}
		consumers = append(consumers, ordered)
	}
	return consumers
}

// warnShadowedConsumers logs a warning for each consumer identity that an earlier
// consumer entry also matches. A lookup for exactly that identity selects the earlier
// entry, because the first matching entry wins, so the later entry is never used for
// its own identity. This usually means a general entry comes before a specific one.
// Only the first shadowing entry is reported for each identity.
func warnShadowedConsumers(ctx context.Context, g *Graph) {
	ordered := g.orderedIdentities()
	for j, later := range ordered {
		for _, earlier := range ordered[:j] {
			if earlier.order == later.order || !shadows(earlier.identity, later.identity) {
				continue
			}
			slog.WarnContext(ctx, "credential consumer identity is shadowed by an earlier entry and is never selected for its own identity; put more specific entries first",
				slog.String("identity", later.identity.String()), slog.Int("position", later.order),
				slog.String("shadowedBy", earlier.identity.String()), slog.Int("shadowedByPosition", earlier.order))
			break
		}
	}
}

// shadows reports whether earlier hides later: a lookup for later's own identity
// always selects earlier, because earlier comes first and also matches it. A path with
// one brace group, such as the "{prefix,prefix/**}" that a legacy pathprefix is
// converted to, stands for one lookup per alternative, and earlier must match all of
// them.
func shadows(earlier, later runtime.Identity) bool {
	path, ok := later[runtime.IdentityAttributePath]
	if !ok {
		return later.Match(earlier)
	}
	for _, alternative := range braceAlternatives(path) {
		lookup := later.Clone()
		lookup[runtime.IdentityAttributePath] = alternative
		if !lookup.Match(earlier) {
			return false
		}
	}
	return true
}

// braceAlternatives expands a single, unnested "{a,b}" group. Any other pattern is
// returned unchanged.
func braceAlternatives(pattern string) []string {
	open, end := strings.IndexByte(pattern, '{'), strings.LastIndexByte(pattern, '}')
	if open < 0 || end < open || strings.ContainsAny(pattern[open+1:end], "{}\\") || strings.ContainsAny(pattern[:open]+pattern[end+1:], "{}") {
		return []string{pattern}
	}
	var result []string
	for _, alternative := range strings.Split(pattern[open+1:end], ",") {
		result = append(result, pattern[:open]+alternative+pattern[end+1:])
	}
	return result
}

// processDirectCredentials handles the first phase of credential processing:
// 1. Extracts credentials resolvable without plugins (DirectCredentials or typed credentials known to the scheme)
// 2. Separates them from credentials requiring plugin-based resolution
// 3. Stores resolved credentials as runtime.Typed on their identity nodes
// 4. Returns remaining consumers with plugin-based credentials
func processDirectCredentials(ctx context.Context, g *Graph, consumers []orderedConsumer) ([]orderedConsumer, error) {
	remaining := make([]orderedConsumer, 0, len(consumers))

	for _, consumer := range consumers {
		resolved, unresolved, err := extractResolvable(ctx, g, consumer.Credentials)
		if err != nil {
			return nil, fmt.Errorf("extracting credentials for consumer identities %v failed: %w", consumer.Identities, err)
		}
		consumer.Credentials = unresolved

		if resolved != nil {
			for _, identity := range consumer.identities {
				node := identity.String()
				if err := g.addIdentity(identity); err != nil {
					return nil, err
				}
				g.setOrder(node, consumer.index)
				g.setCredentials(node, resolved)
			}
		}

		if len(consumer.Credentials) > 0 {
			remaining = append(remaining, consumer)
		}
	}

	return remaining, nil
}

// processPluginBasedEdges handles the second phase of credential processing:
// For each consumer identity that has plugin-based credentials, call processConsumerCredential
func processPluginBasedEdges(ctx context.Context, g *Graph, consumers []orderedConsumer) error {
	for _, consumer := range consumers {
		for _, identity := range consumer.identities {
			node := identity.String()
			if err := g.addIdentity(identity); err != nil {
				return err
			}
			g.setOrder(node, consumer.index)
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
		return fmt.Errorf("could not get consumer identity for %v: %w", credential, err)
	}
	if err := g.addIdentity(credentialIdentity); err != nil {
		return fmt.Errorf("could not add identity %q to graph: %w", credential, err)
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
