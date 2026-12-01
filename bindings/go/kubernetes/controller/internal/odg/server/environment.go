package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// Name is the name of the service: its service name in the telemetry unless
// telemetry.config names another, and the prefix of its temporary directory.
const Name = "odg"

// UserAgent is the User-Agent of the HTTP requests of the service.
const UserAgent = "ocm-odg"

// pluginShutdown bounds stopping the plugins when an environment is closed.
const pluginShutdown = 5 * time.Second

// Environment is what every command of the odg binary works with, the service itself
// included: the configuration, the OCM plugins, the one credential graph of the process
// and the database.
type Environment struct {
	// Config is the complete OCM configuration of the process.
	Config *genericv1.Config
	// ODG is its odg.config.ocm.software, merged, validated and with defaults applied.
	ODG *odgv1alpha1.Config
	// Plugins is the plugin manager: the repository and resource access types the
	// process can read.
	Plugins *manager.PluginManager
	// Credentials is the credential graph of the process. Everything that needs a
	// secret resolves it here: once, when it starts, because the graph logs every
	// resolution of plain credentials.
	Credentials credentials.Resolver
	// Store is the database. Whether its schema is migrated is up to the command.
	Store *store.Store
	// TempDir is a directory of this process below the tempFolder of
	// filesystem.config. It is removed when the environment is closed.
	TempDir string
	// Owner names this process wherever it takes a lease in the database (tasks,
	// operations, the first activation of a triage policy). It is unique per process.
	Owner string

	closers []func() error
}

// Open builds the environment of a process from its configuration and connects to the
// database. The caller closes it.
//
// The login of the database is resolved from the credential graph by the consumer
// identity PostgreSQL/v1 of database.host, database.port and database.name; without
// credentials for it Open fails.
func Open(ctx context.Context, cfg *genericv1.Config) (_ *Environment, err error) {
	env := &Environment{Config: cfg}
	defer func() {
		if err != nil {
			err = errors.Join(err, env.Close())
		}
	}()

	if env.ODG, err = odgv1alpha1.LookupConfig(cfg); err != nil {
		return nil, err
	}
	if env.Owner, err = owner(); err != nil {
		return nil, err
	}
	if err := env.tempDir(); err != nil {
		return nil, err
	}
	if err := env.plugins(ctx); err != nil {
		return nil, err
	}

	database := env.ODG.Database
	user, password, err := DatabaseLogin(ctx, env.Credentials, database.Host, database.Port, database.Name)
	if err != nil {
		return nil, err
	}
	env.Store, err = store.Open(ctx, store.ConnConfig{
		Host:     database.Host,
		Port:     database.Port,
		Database: database.Name,
		SSLMode:  database.SSLMode,
		User:     user,
		Password: password,
	}, database.MaxConns)
	if err != nil {
		return nil, err
	}
	env.closers = append(env.closers, func() error {
		env.Store.Close()
		return nil
	})
	return env, nil
}

// Close closes the database, stops the plugins and removes the temporary directory.
func (e *Environment) Close() error {
	var errs []error
	for i := len(e.closers) - 1; i >= 0; i-- {
		errs = append(errs, e.closers[i]())
	}
	e.closers = nil
	return errors.Join(errs...)
}

// DatabaseLogin resolves the user and the password of a PostgreSQL database from the
// credential graph, by the consumer identity PostgreSQL/v1 of its host, port and name.
func DatabaseLogin(ctx context.Context, creds credentials.Resolver, host string, port int, database string) (user, password string, err error) {
	identity := identityv1.PostgreSQL(host, port, database)
	missing := func(cause error) error {
		return fmt.Errorf("no credentials for PostgreSQL database %q on %s:%d: credentials.config.ocm.software needs a consumer with the identity "+
			"{type: %s, hostname: %s, port: %q, path: %s} and credentials with the properties %s and %s: %w",
			database, host, port, identityv1.PostgreSQLVersionedType, host, identity[ocmruntime.IdentityAttributePort], database,
			identityv1.CredentialUsername, identityv1.CredentialPassword, cause)
	}
	resolved, err := creds.Resolve(ctx, identity)
	if errors.Is(err, credentials.ErrNotFound) {
		return "", "", missing(err)
	}
	if err != nil {
		return "", "", fmt.Errorf("resolving the credentials for PostgreSQL database %q on %s:%d: %w", database, host, port, err)
	}
	properties, err := identityv1.CredentialProperties(resolved)
	if err != nil {
		return "", "", fmt.Errorf("credentials for PostgreSQL database %q on %s:%d: %w", database, host, port, err)
	}
	user, password = properties[identityv1.CredentialUsername], properties[identityv1.CredentialPassword]
	if user == "" {
		return "", "", missing(fmt.Errorf("the credentials have no %s", identityv1.CredentialUsername))
	}
	return user, password, nil
}

// owner returns a name for this process that no other process has: the host name,
// which in a cluster is the name of the pod, and a random suffix.
func owner() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		host = Name
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	return host + "/" + hex.EncodeToString(suffix), nil
}

// tempDir creates the directory of this process in the tempFolder of filesystem.config,
// which defaults to the temporary directory of the system and has to exist. Closing the
// environment removes the directory again, and nothing outside the tempFolder.
func (e *Environment) tempDir() error {
	filesystem, err := filesystemv1alpha1.LookupConfig(e.Config)
	if err != nil {
		return err
	}
	parent, err := os.OpenRoot(*filesystem.TempFolder)
	if err != nil {
		return fmt.Errorf("temporary directory: %w", err)
	}
	dir, err := os.MkdirTemp(parent.Name(), Name+"-")
	if err != nil {
		return errors.Join(fmt.Errorf("temporary directory: %w", err), parent.Close())
	}
	e.TempDir = dir
	e.closers = append(e.closers, func() error {
		return errors.Join(parent.RemoveAll(filepath.Base(dir)), parent.Close())
	})
	return nil
}

// plugins builds the plugin manager and the credential graph. The plugins write their
// temporary files and the OCI blob cache below the temporary directory of the process.
func (e *Environment) plugins(ctx context.Context) error {
	cacheConfig, err := ocicachev1alpha1.LookupConfig(e.Config)
	if err != nil {
		return err
	}
	blobCache, err := setup.NewBlobCache(e.TempDir, cacheConfig)
	if err != nil {
		return fmt.Errorf("oci blob cache: %w", err)
	}
	plugins, err := setup.NewPluginManager(ctx, e.Config, slog.Default(), setup.WithTempDir(e.TempDir), setup.WithBlobCache(blobCache))
	if err != nil {
		return err
	}
	e.Plugins = plugins
	e.closers = append(e.closers, func() error {
		// The process may be ending because its context is done: the plugins are
		// stopped regardless.
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pluginShutdown)
		defer cancel()
		return plugins.Shutdown(stopCtx)
	})
	// With the identity types registered, configured identities may be spelled with or
	// without version, and are looked up by the unversioned type.
	if err := plugins.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(identityv1.Provider{}); err != nil {
		return fmt.Errorf("register credential types: %w", err)
	}
	e.Credentials, err = setup.NewCredentialGraph(ctx, e.Config, setup.CredentialGraphOptions{PluginManager: plugins})
	return err
}
