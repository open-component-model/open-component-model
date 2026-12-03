package v1alpha1

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

const (
	// ConfigType defines the type identifier for ClamAV scanner configurations.
	ConfigType = "clamav.scanner.config.ocm.software"
)

// Defaults LookupConfig applies to settings that are not configured. The defaults of
// the server settings are those of the server package.
const (
	// DefaultMaxConcurrentScans is the default of Config.MaxConcurrentScans.
	DefaultMaxConcurrentScans = 2
	// DefaultScanTimeout is the default of Config.ScanTimeout.
	DefaultScanTimeout = 30 * time.Minute
	// DefaultBinary is the default of Config.Binary.
	DefaultBinary = "clamscan"
	// DefaultFreshclamBinary is the default of Config.FreshclamBinary.
	DefaultFreshclamBinary = "freshclam"
	// DefaultDBMirror is where the signature database comes from when Config.DBMirror
	// is not configured: the mirrors of the ClamAV project.
	DefaultDBMirror = "database.clamav.net"
	// DefaultDBRefreshInterval is the default of Config.DBRefreshInterval.
	DefaultDBRefreshInterval = 6 * time.Hour
	// DefaultDBDownloadTimeout is the default of Config.DBDownloadTimeout.
	DefaultDBDownloadTimeout = 30 * time.Minute
	// DefaultDBMaxAge is the default of Config.DBMaxAge: the age from which ClamAV
	// itself warns about its signatures.
	DefaultDBMaxAge = 7 * 24 * time.Hour

	// MaxFileSizeLimit is the largest file ClamAV can scan, 2 GiB - 1 byte, and so the
	// largest value of Config.MaxFileSize.
	MaxFileSizeLimit int64 = 1<<31 - 1
	// DefaultMaxFileSize is the default of Config.MaxFileSize: the largest ClamAV scans.
	DefaultMaxFileSize = MaxFileSizeLimit
	// DefaultMaxScanSize is the default of Config.MaxScanSize, 20 GiB.
	DefaultMaxScanSize int64 = 20 << 30
	// DefaultMaxRecursion is the default of Config.MaxRecursion.
	DefaultMaxRecursion = 50
	// DefaultMaxFiles is the default of Config.MaxFiles.
	DefaultMaxFiles = 1_000_000
	// DefaultMaxFileScanTime is the default of Config.MaxFileScanTime.
	DefaultMaxFileScanTime = 30 * time.Minute
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config configures the ClamAV scanner service.
//
// Example:
//
//	type: clamav.scanner.config.ocm.software/v1alpha1
//	server:
//	  bindAddress: ":8080"
//	maxConcurrentScans: 2
//	scanTimeout: 30m
//	cacheDir: /var/cache/clamav
//	dbMirror: https://clamav-mirror.example.org
//	dbRefreshInterval: 6h
//	dbMaxAge: 168h
//	maxFileSize: 2147483647
//	maxScanSize: 21474836480
//	maxRecursion: 50
//
// The limits bound what ClamAV does with one file of the scanned content. A file that
// exceeds one of them is not clean: it is reported as not scanned.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=clamav.scanner.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=clamav.scanner.config.ocm.software
	Type runtime.Type `json:"type"`

	// Server configures the listener of the scanner service.
	Server *serverv1alpha1.Server `json:"server,omitzero"`

	// MaxConcurrentScans is the number of scans the service runs at once; a further
	// request is answered 429. Every scan runs one clamscan process, which loads the
	// signature database into its memory: about 1 GiB each. Default: 2.
	// +ocm:jsonschema-gen:minimum=0
	MaxConcurrentScans int `json:"maxConcurrentScans,omitempty"`

	// ScanTimeout bounds the one run of clamscan of a scan, which covers the files of
	// every platform of the artifact. Default: 30m.
	ScanTimeout *typesv1.Duration `json:"scanTimeout,omitzero"`

	// Binary is the name or path of the clamscan executable. Default: clamscan, looked
	// up on PATH.
	Binary string `json:"binary,omitempty"`

	// FreshclamBinary is the name or path of the freshclam executable, which downloads
	// the signature database. Default: freshclam, looked up on PATH.
	FreshclamBinary string `json:"freshclamBinary,omitempty"`

	// CacheDir is the directory that holds the signature database. It belongs to one
	// scanner process, and needs room for two databases while the database is
	// replaced. Default: the directory "clamav" in the system's temporary directory.
	CacheDir string `json:"cacheDir,omitempty"`

	// DBMirror is where the signature database is downloaded from instead of the
	// mirrors of the ClamAV project: the host name, with a port if it needs one, or
	// the http or https URL of a private mirror that serves the database files.
	// Default: database.clamav.net.
	DBMirror string `json:"dbMirror,omitempty"`

	// DBRefreshInterval is how often the scanner service looks for newer signatures.
	// Default: 6h.
	DBRefreshInterval *typesv1.Duration `json:"dbRefreshInterval,omitzero"`

	// DBDownloadTimeout bounds one run of freshclam, which downloads the signature
	// database or what has changed in it. Default: 30m.
	DBDownloadTimeout *typesv1.Duration `json:"dbDownloadTimeout,omitzero"`

	// DBMaxAge is the age of the signatures, counted from when the newest of them were
	// published, beyond which the scanner is not ready. Default: 168h.
	DBMaxAge *typesv1.Duration `json:"dbMaxAge,omitzero"`

	// MaxFileSize is the size in bytes above which a file is not scanned. ClamAV cannot
	// scan a file of 2 GiB or more. Default and maximum: 2147483647.
	// +ocm:jsonschema-gen:minimum=0
	// +ocm:jsonschema-gen:maximum=2147483647
	MaxFileSize int64 `json:"maxFileSize,omitempty"`

	// MaxScanSize is the amount of data in bytes ClamAV scans of one file and of
	// everything it unpacks from it; what lies beyond is not scanned.
	// Default: 21474836480 (20 GiB).
	// +ocm:jsonschema-gen:minimum=0
	MaxScanSize int64 `json:"maxScanSize,omitempty"`

	// MaxRecursion is how deep ClamAV unpacks archives inside of archives; what lies
	// deeper is not scanned. Default: 50.
	// +ocm:jsonschema-gen:minimum=0
	MaxRecursion int `json:"maxRecursion,omitempty"`

	// MaxFiles is the number of files ClamAV unpacks from one file; further ones are not
	// scanned. Default: 1000000.
	// +ocm:jsonschema-gen:minimum=0
	MaxFiles int `json:"maxFiles,omitempty"`

	// MaxFileScanTime is how long ClamAV may take for one file and everything it
	// unpacks from it; a file that takes longer is not scanned to its end.
	// Default: 30m.
	MaxFileScanTime *typesv1.Duration `json:"maxFileScanTime,omitzero"`
}

// Validate checks the configuration as a whole. A value of zero stands for "not
// configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// mirrorHost is a host name or address with an optional port, as freshclam takes a
// mirror that is not a URL.
var mirrorHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)

// validate checks the configuration. An entry that is going to be merged with others
// is not complete: it may name half of a key pair.
func (c *Config) validate(complete bool) error {
	errs := []error{c.Server.Validate(complete)}
	for _, number := range []struct {
		name  string
		value int64
		def   int64
	}{
		{"maxConcurrentScans", int64(c.MaxConcurrentScans), DefaultMaxConcurrentScans},
		{"maxFileSize", c.MaxFileSize, DefaultMaxFileSize},
		{"maxScanSize", c.MaxScanSize, DefaultMaxScanSize},
		{"maxRecursion", int64(c.MaxRecursion), DefaultMaxRecursion},
		{"maxFiles", int64(c.MaxFiles), DefaultMaxFiles},
	} {
		if number.value < 0 {
			errs = append(errs, fmt.Errorf("invalid value for %s: %d, must not be negative (0 means the default of %d)", number.name, number.value, number.def))
		}
	}
	if c.MaxFileSize > MaxFileSizeLimit {
		errs = append(errs, fmt.Errorf("invalid value for maxFileSize: %d, ClamAV scans no file larger than %d bytes", c.MaxFileSize, MaxFileSizeLimit))
	}
	if c.DBMirror != "" {
		if err := validateMirror(c.DBMirror); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs,
		positive("scanTimeout", c.ScanTimeout),
		positive("dbRefreshInterval", c.DBRefreshInterval),
		positive("dbDownloadTimeout", c.DBDownloadTimeout),
		positive("dbMaxAge", c.DBMaxAge),
		positive("maxFileScanTime", c.MaxFileScanTime),
	)
	return errors.Join(errs...)
}

// validateMirror checks that a mirror is a host name with an optional port or an http
// or https URL. The value is written into the configuration file of freshclam, one
// setting per line, so it must be a single word.
func validateMirror(mirror string) error {
	if !strings.Contains(mirror, "://") {
		if !mirrorHost.MatchString(mirror) {
			return fmt.Errorf("invalid dbMirror %q: must be a host name, with a port if needed, or an http or https URL", mirror)
		}
		return nil
	}
	u, err := url.Parse(mirror)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		strings.ContainsFunc(mirror, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("invalid dbMirror %q: must be a host name, with a port if needed, or an http or https URL without credentials", mirror)
	}
	return nil
}

// positive rejects a configured duration that is not positive.
func positive(name string, d *typesv1.Duration) error {
	if d != nil && time.Duration(*d) <= 0 {
		return fmt.Errorf("invalid value for %s: %s, must be positive", name, time.Duration(*d))
	}
	return nil
}

// LookupConfig validates every ClamAV scanner configuration in cfg, merges them and
// applies the defaults.
//
// It never returns nil without an error: without an entry, and for a nil cfg, the result
// is the default configuration. In the result the server, every duration and every
// limit are set. CacheDir and DBMirror have no default here and stay empty when they are
// not configured.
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
				return nil, fmt.Errorf("failed to decode clamav scanner config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid clamav scanner config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// A key pair may come from two entries: only the merged configuration can be checked.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid clamav scanner config: %w", err)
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
		if c.FreshclamBinary != "" {
			merged.FreshclamBinary = c.FreshclamBinary
		}
		if c.CacheDir != "" {
			merged.CacheDir = c.CacheDir
		}
		if c.DBMirror != "" {
			merged.DBMirror = c.DBMirror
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
		if c.MaxFileSize != 0 {
			merged.MaxFileSize = c.MaxFileSize
		}
		if c.MaxScanSize != 0 {
			merged.MaxScanSize = c.MaxScanSize
		}
		if c.MaxRecursion != 0 {
			merged.MaxRecursion = c.MaxRecursion
		}
		if c.MaxFiles != 0 {
			merged.MaxFiles = c.MaxFiles
		}
		if c.MaxFileScanTime != nil {
			merged.MaxFileScanTime = c.MaxFileScanTime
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
	if c.FreshclamBinary == "" {
		c.FreshclamBinary = DefaultFreshclamBinary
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
	if c.MaxFileSize == 0 {
		c.MaxFileSize = DefaultMaxFileSize
	}
	if c.MaxScanSize == 0 {
		c.MaxScanSize = DefaultMaxScanSize
	}
	if c.MaxRecursion == 0 {
		c.MaxRecursion = DefaultMaxRecursion
	}
	if c.MaxFiles == 0 {
		c.MaxFiles = DefaultMaxFiles
	}
	if c.MaxFileScanTime == nil {
		c.MaxFileScanTime = typesv1.NewDuration(DefaultMaxFileScanTime)
	}
}
