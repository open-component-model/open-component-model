package v1alpha1

import (
	"errors"
	"fmt"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	fetchv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/fetch/v1alpha1"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

const (
	// ConfigType defines the type identifier for Trivy scanner configurations.
	ConfigType = "trivy.scanner.config.ocm.software"
)

// Defaults LookupConfig applies to settings that are not configured. The defaults of
// the server settings are those of the server package.
const (
	// DefaultMaxConcurrentScans is the default of Config.MaxConcurrentScans.
	DefaultMaxConcurrentScans = 2
	// DefaultScanTimeout is the default of Config.ScanTimeout.
	DefaultScanTimeout = 10 * time.Minute
	// DefaultBinary is the default of Config.Binary.
	DefaultBinary = "trivy"
	// DefaultDBRefreshInterval is the default of Config.DBRefreshInterval.
	DefaultDBRefreshInterval = 6 * time.Hour
	// DefaultDBDownloadTimeout is the default of Config.DBDownloadTimeout.
	DefaultDBDownloadTimeout = 30 * time.Minute
	// DefaultDBMaxAge is the default of Config.DBMaxAge. Trivy publishes a vulnerability
	// database every six hours and asks for an update after a day; five days are twenty
	// refreshes missed. It is the limit Grype sets itself, so that the vulnerability
	// scanners of one installation stop at the same age.
	DefaultDBMaxAge = 120 * time.Hour
	// DefaultLayerCacheMaxBytes is the default of Config.LayerCacheMaxBytes.
	DefaultLayerCacheMaxBytes = 256 << 20
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config configures the Trivy scanner: the scanner service, and the Trivy that
// "ocm scan" runs locally.
//
// Example:
//
//	type: trivy.scanner.config.ocm.software/v1alpha1
//	server:
//	  bindAddress: ":8080"
//	maxConcurrentScans: 2
//	scanTimeout: 10m
//	binary: trivy
//	cacheDir: /var/cache/trivy
//	dbRefreshInterval: 6h
//
// The server settings and maxConcurrentScans only matter to the scanner service.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=trivy.scanner.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=trivy.scanner.config.ocm.software
	Type runtime.Type `json:"type"`

	// Server configures the listener of the scanner service.
	Server *serverv1alpha1.Server `json:"server,omitzero"`

	// MaxConcurrentScans is the number of scans the service runs at once; a further
	// request is answered 429. Every scan runs one Trivy process at a time. Default: 2.
	// +ocm:jsonschema-gen:minimum=0
	MaxConcurrentScans int `json:"maxConcurrentScans,omitempty"`

	// ScanTimeout bounds one run of Trivy. A scan runs Trivy once per platform of the
	// artifact, one after the other. Default: 10m.
	ScanTimeout *typesv1.Duration `json:"scanTimeout,omitzero"`

	// Binary is the name or path of the Trivy executable. Default: trivy, looked up on
	// PATH.
	Binary string `json:"binary,omitempty"`

	// CacheDir is the directory that holds the vulnerability database and the Java
	// index database. It belongs to one scanner process. Default: Trivy's own cache
	// directory for "ocm scan"; the directory "trivy" in the system's temporary
	// directory for the scanner service.
	CacheDir string `json:"cacheDir,omitempty"`

	// DBRepository is the OCI repository the vulnerability database is downloaded from,
	// or several separated by commas in order of priority. Default: Trivy's own.
	DBRepository string `json:"dbRepository,omitempty"`

	// JavaDBRepository is the OCI repository the Java index database is downloaded
	// from, or several separated by commas in order of priority. Default: Trivy's own.
	JavaDBRepository string `json:"javaDBRepository,omitempty"`

	// DBRefreshInterval is how often the scanner service downloads the databases again.
	// Default: 6h.
	DBRefreshInterval *typesv1.Duration `json:"dbRefreshInterval,omitzero"`

	// DBDownloadTimeout bounds the download of one database. The vulnerability database
	// is about 140 MiB, the Java index database about 1 GiB. Default: 30m.
	DBDownloadTimeout *typesv1.Duration `json:"dbDownloadTimeout,omitzero"`

	// DBMaxAge is the age of the vulnerability database, counted from when it was
	// built, beyond which the scanner is not ready: a service whose refreshes keep
	// failing stops answering with what an old database knows. "ocm scan" applies it
	// as well, except with --skip-db-update, which scans with the database that is
	// there whatever its age. Default: 120h.
	DBMaxAge *typesv1.Duration `json:"dbMaxAge,omitzero"`

	// Fetch configures whether the scanner service fetches content itself when it is
	// told where an image is instead of being sent it. Trivy then pulls the image
	// from the registry and keeps what it found in each layer in a cache below
	// CacheDir, so that a layer it has analysed is neither downloaded nor analysed
	// again. It does not matter to "ocm scan". Default: off.
	Fetch *fetchv1alpha1.Fetch `json:"fetch,omitzero"`

	// LayerCacheMaxBytes bounds the cache of analysed layers the scanner service
	// keeps when it fetches images itself. There is one cache per scan that runs at
	// the same time (maxConcurrentScans of them at most), each in a directory of its
	// own below CacheDir; a cache that has grown beyond the bound is emptied before
	// the next scan uses it. Default: 268435456 (256 MiB).
	// +ocm:jsonschema-gen:minimum=0
	LayerCacheMaxBytes int64 `json:"layerCacheMaxBytes,omitempty"`
}

// Validate checks the configuration as a whole. A value of zero stands for "not
// configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. An entry that is going to be merged with others
// is not complete: it may name half of a key pair.
func (c *Config) validate(complete bool) error {
	errs := []error{c.Server.Validate(complete), c.Fetch.Validate()}
	if c.LayerCacheMaxBytes < 0 {
		errs = append(errs, fmt.Errorf("invalid value for layerCacheMaxBytes: %d, must not be negative (0 means the default of %d)", c.LayerCacheMaxBytes, DefaultLayerCacheMaxBytes))
	}
	if c.MaxConcurrentScans < 0 {
		errs = append(errs, fmt.Errorf("invalid value for maxConcurrentScans: %d, must not be negative (0 means the default of %d)", c.MaxConcurrentScans, DefaultMaxConcurrentScans))
	}
	errs = append(errs,
		positive("scanTimeout", c.ScanTimeout),
		positive("dbRefreshInterval", c.DBRefreshInterval),
		positive("dbDownloadTimeout", c.DBDownloadTimeout),
		positive("dbMaxAge", c.DBMaxAge),
	)
	return errors.Join(errs...)
}

// positive rejects a configured duration that is not positive.
func positive(name string, d *typesv1.Duration) error {
	if d != nil && time.Duration(*d) <= 0 {
		return fmt.Errorf("invalid value for %s: %s, must be positive", name, time.Duration(*d))
	}
	return nil
}

// LookupConfig validates every Trivy scanner configuration in cfg, merges them and
// applies the defaults.
//
// It never returns nil without an error: without an entry, and for a nil cfg, the result
// is the default configuration. In the result the server and every duration are set.
// CacheDir and the database repositories have no default here and stay empty when they
// are not configured.
func LookupConfig(cfg *genericv1.Config) (*Config, error) {
	var cfgs []*Config
	if cfg != nil {
		filtered, err := genericv1.Filter(cfg, &genericv1.FilterOptions{
			ConfigTypes: []runtime.Type{
				runtime.NewVersionedType(ConfigType, Version),
				runtime.NewUnversionedType(ConfigType),
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to filter config: %w", err)
		}
		cfgs = make([]*Config, 0, len(filtered.Configurations))
		for _, entry := range filtered.Configurations {
			var config Config
			if err := Scheme.Convert(entry, &config); err != nil {
				return nil, fmt.Errorf("failed to decode trivy scanner config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid trivy scanner config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// A key pair may come from two entries: only the merged configuration can be checked.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid trivy scanner config: %w", err)
	}
	merged.applyDefaults()
	return merged, nil
}

// Merge merges the provided configs into a single config. For every setting the last
// configured value wins. No defaults are applied.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		merged.Server = serverv1alpha1.Merge(merged.Server, c.Server)
		if c.MaxConcurrentScans != 0 {
			merged.MaxConcurrentScans = c.MaxConcurrentScans
		}
		if c.ScanTimeout != nil {
			merged.ScanTimeout = c.ScanTimeout
		}
		if c.Binary != "" {
			merged.Binary = c.Binary
		}
		if c.CacheDir != "" {
			merged.CacheDir = c.CacheDir
		}
		if c.DBRepository != "" {
			merged.DBRepository = c.DBRepository
		}
		if c.JavaDBRepository != "" {
			merged.JavaDBRepository = c.JavaDBRepository
		}
		if c.DBRefreshInterval != nil {
			merged.DBRefreshInterval = c.DBRefreshInterval
		}
		if c.DBDownloadTimeout != nil {
			merged.DBDownloadTimeout = c.DBDownloadTimeout
		}
		if c.DBMaxAge != nil {
			merged.DBMaxAge = c.DBMaxAge
		}
		merged.Fetch = fetchv1alpha1.Merge(merged.Fetch, c.Fetch)
		if c.LayerCacheMaxBytes != 0 {
			merged.LayerCacheMaxBytes = c.LayerCacheMaxBytes
		}
	}

	return merged
}

// applyDefaults sets what is not configured to its default.
func (c *Config) applyDefaults() {
	c.Server = serverv1alpha1.WithDefaults(c.Server)
	if c.MaxConcurrentScans == 0 {
		c.MaxConcurrentScans = DefaultMaxConcurrentScans
	}
	if c.ScanTimeout == nil {
		c.ScanTimeout = typesv1.NewDuration(DefaultScanTimeout)
	}
	if c.Binary == "" {
		c.Binary = DefaultBinary
	}
	if c.DBRefreshInterval == nil {
		c.DBRefreshInterval = typesv1.NewDuration(DefaultDBRefreshInterval)
	}
	if c.DBDownloadTimeout == nil {
		c.DBDownloadTimeout = typesv1.NewDuration(DefaultDBDownloadTimeout)
	}
	if c.DBMaxAge == nil {
		c.DBMaxAge = typesv1.NewDuration(DefaultDBMaxAge)
	}
	if c.LayerCacheMaxBytes == 0 {
		c.LayerCacheMaxBytes = DefaultLayerCacheMaxBytes
	}
}
