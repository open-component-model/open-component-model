package credentials

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	remotecredentials "github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"

	"ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// MapCredentials converts a [credentialsv1.OCICredentials] to a remotecredentials.Credential.
// A nil input yields an empty [remotecredentials.Credential].
func MapCredentials(credentials *v1.OCICredentials) remotecredentials.Credential {
	if credentials == nil {
		return remotecredentials.Credential{}
	}
	cred := remotecredentials.Credential{}
	cred.Username = credentials.Username
	cred.Password = credentials.Password
	cred.AccessToken = credentials.AccessToken
	cred.RefreshToken = credentials.RefreshToken
	return cred
}

// CredentialFunc creates a function that returns credentials based on host and port matching.
// An identity without a port matches the hostname on any port; an identity with a port matches only that port.
// It takes an identity map and [credentialsv1.OCICredentials] as input and returns a function that can be
// used with the ORAS client for authentication.
//
// The returned function will:
//   - Return the provided credentials if the host and port match the identity
//   - Return empty credentials if there's a mismatch
//   - Return an error if the hostport string is invalid
//
// Example:
//
//	identity := &identityv1.OCIRegistryIdentity{
//		Hostname: "example.com",
//		Port:     "443",
//	}
//	credentials := &credentialsv1.OCICredentials{
//		Username: "user",
//		Password: "pass",
//	}
//	credFunc := CredentialFunc(identity, credentials)
//
// This will create a function that checks if the host and port match "example.com:443",
// and returns the provided credentials if they do. If the host and port don't match,
// it will return empty credentials.
func CredentialFunc(identity *identityv1.OCIRegistryIdentity, credentials *v1.OCICredentials) remotecredentials.CredentialFunc {
	credential := MapCredentials(credentials)
	hasHost := identity != nil && identity.Hostname != ""
	hasPort := identity != nil && identity.Port != ""

	return func(ctx context.Context, resource properties.Resource) (remotecredentials.Credential, error) {
		// Registry is the canonical registry name: lower-cased, and docker.io rather than
		// registry-1.docker.io. Host() maps the latter back.
		hostport := resource.Registry
		actualHost, actualPort, err := net.SplitHostPort(hostport)
		if err != nil {
			// it can happen that no port is given here
			err, addrError := errors.AsType[*net.AddrError](err)
			portIsMissing := addrError && err.Err == "missing port in address"
			if !portIsMissing {
				return remotecredentials.Credential{}, fmt.Errorf("failed to split host and port: %w", err)
			}
			// Unlike url.Hostname, the registry keeps the brackets of a portless IPv6 address.
			actualHost = hostport
			if strings.HasPrefix(actualHost, "[") && strings.HasSuffix(actualHost, "]") {
				actualHost = actualHost[1 : len(actualHost)-1]
			}
		}
		// Host names are case-insensitive, but the identity keeps the case written in the base URL.
		// Docker Hub identities may use either docker.io or the registry-1.docker.io endpoint.
		hostMismatch := hasHost &&
			!strings.EqualFold(identity.Hostname, actualHost) &&
			!strings.EqualFold(identity.Hostname, resource.Host())
		portMismatch := hasPort && identity.Port != actualPort
		if hostMismatch || portMismatch {
			return remotecredentials.EmptyCredential, nil
		}
		return credential, nil
	}
}

// Resolving of credentials is an expensive operation and we might receive many requests from different
// graph transformers or nodes requesting access to a registry at once. In this case it is advisable to
// deduplicate the requests as most credential helpers do not deal well with multiple concurrent calls due
// to the protocol relying on binary execution on many operating systems.
var storeConcurrencyMu sync.Mutex

// ResolveV1DockerConfigCredentials resolves credentials from a Docker configuration
// for a given identity. It supports both file-based and in-memory Docker configurations.
//
// The function will:
//   - Load credentials from the specified Docker config source
//   - Match the credentials against the provided identity
//   - Return [v1.OCICredentials] if a match is found, or nil if no credentials are found
func ResolveV1DockerConfigCredentials(ctx context.Context, dockerConfig v1.DockerConfig, identity runtime.Identity) (*v1.OCICredentials, error) {
	credStore, err := getStore(ctx, dockerConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve credentials store: %w", err)
	}

	oci := identityv1.FromIdentity(identity)
	if oci == nil || oci.Hostname == "" {
		slog.DebugContext(ctx, "no hostname provided, skipping credential resolution, since docker configs"+
			"cannot resolve without hostname", "identity", identity)
		return nil, nil
	}

	hostname := oci.Hostname
	// this is a special case
	// The Docker CLI expects that the credentials of
	// the registry 'docker.io' will be added under the key "https://index.docker.io/v1/".
	// See: https://github.com/moby/moby/blob/v24.0.2/registry/config.go#L25-L48
	if hostname == "docker.io" {
		hostname = "index.docker.io"
	}

	logger := slog.With("hostname", hostname, "identity", identity.String())
	storeConcurrencyMu.Lock()
	defer storeConcurrencyMu.Unlock()
	logger.DebugContext(ctx, "getting credentials")
	cred, err := credStore.Get(ctx, hostname)
	if err != nil {
		return nil, fmt.Errorf("failed to get credentials for %q: %w", hostname, err)
	}
	if cred == remotecredentials.EmptyCredential && oci.Port != "" {
		// because ORAS stores docker credentials including its port if defined, we'll try
		// once more including the port with the hostname. (For ghcr.io no port is there, but we
		// default the port to 443 so trying it with that in the first time would fail that's why
		// this is a fallback try).
		hostname = fmt.Sprintf("%s:%s", hostname, oci.Port)
		logger.DebugContext(ctx, "attempting secondary credentials lookup via hostname:port")
		cred, err = credStore.Get(ctx, hostname)
		if err != nil {
			return nil, fmt.Errorf("failed to get credentials for %q with port: %w", hostname, err)
		}
	}
	if cred == remotecredentials.EmptyCredential {
		logger.DebugContext(ctx, "no credentials found")
		return nil, nil
	}

	logger.DebugContext(ctx, "credentials found", "username", cred.Username)

	return &v1.OCICredentials{
		Type:         runtime.NewVersionedType(v1.OCICredentialsType, v1.Version),
		Username:     cred.Username,
		Password:     cred.Password,
		AccessToken:  cred.AccessToken,
		RefreshToken: cred.RefreshToken,
	}, nil
}

// getStore creates a credential store based on the provided Docker configuration.
// It supports three modes of operation:
//   - Default mode: Uses system default Docker config locations
//   - Inline config: Uses a provided JSON configuration string
//   - File-based: Uses a specified Docker config file
//
// The function handles:
//   - Shell expansion for file paths (e.g., ~ for home directory)
//   - Temporary file creation for inline configurations
//   - Integration with the native host credential store
func getStore(ctx context.Context, dockerConfig v1.DockerConfig) (remotecredentials.Store, error) {
	// Determine which store creation strategy to use based on the provided configuration
	switch {
	case dockerConfig.DockerConfigFile == "" && dockerConfig.DockerConfig == "":
		return createDefaultStore(ctx)
	case dockerConfig.DockerConfig != "":
		return createInlineConfigStore(ctx, dockerConfig.DockerConfig)
	case dockerConfig.DockerConfigFile != "":
		return createFileBasedStore(ctx, dockerConfig.DockerConfigFile)
	default:
		return nil, fmt.Errorf("invalid docker config: neither default, inline config, nor config file specified")
	}
}

// createDefaultStore creates a credential store using system default Docker config locations
// and attempts to use the native host credential store if available.
func createDefaultStore(ctx context.Context) (remotecredentials.Store, error) {
	slog.DebugContext(ctx, "attempting to load docker config from default locations or native host store")
	// The platform-default native credentials store is detected unless disabled.
	store, err := remotecredentials.NewStoreFromDocker(remotecredentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to create default docker config store: %w", err)
	}
	return store, nil
}

// createInlineConfigStore creates a credential store from an inline JSON configuration.
// It creates a temporary file to store the configuration and loads it into memory.
func createInlineConfigStore(ctx context.Context, config string) (remotecredentials.Store, error) {
	slog.DebugContext(ctx, "using docker config from inline config")
	// Create and return the store
	store, err := remotecredentials.NewMemoryStoreFromDockerConfig([]byte(config))
	if err != nil {
		return nil, fmt.Errorf("failed to create inline config store: %w", err)
	}
	return store, nil
}

// createFileBasedStore creates a credential store from a specified Docker config file.
// It handles shell expansion for the file path and validates the file's existence.
func createFileBasedStore(ctx context.Context, configPath string) (remotecredentials.Store, error) {
	slog.DebugContext(ctx, "using docker config from file", "file", configPath)

	// Handle shell expansion for the config path
	expandedPath, err := expandConfigPath(configPath)
	if err != nil {
		return nil, err
	}

	if _, err := os.Stat(expandedPath); err != nil {
		slog.WarnContext(ctx, "failed to find docker config file, thus the config will not offer any credentials", "path", expandedPath)
	}

	// Create and return the store
	// For file-based stores, if the file does not exist,
	// it counts as an empty store and will not fail here!
	store, err := remotecredentials.NewStore(expandedPath, remotecredentials.StoreOptions{IgnoreDefaultNativeStore: true})
	if err != nil {
		return nil, fmt.Errorf("failed to create file-based config store: %w", err)
	}
	return store, nil
}

// expandConfigPath handles shell expansion for the config file path.
// Currently supports basic home directory expansion of a leading "~"; a "~"
// elsewhere is literal (e.g. Windows 8.3 short names such as RUNNER~1).
func expandConfigPath(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return path, nil
	}
	dirname, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}
	return filepath.Join(dirname, path[1:]), nil
}
