package v1alpha1

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

const (
	// ConfigType defines the type identifier for BDBA scanner configurations.
	ConfigType = "bdba.scanner.config.ocm.software"
)

// Defaults LookupConfig applies to settings that are not configured. The defaults of
// the server settings are those of the server package.
const (
	// DefaultMaxConcurrentScans is the default of Config.MaxConcurrentScans.
	DefaultMaxConcurrentScans = 2
	// DefaultScanTimeout is the default of Config.ScanTimeout. It is below the half
	// hour the service gives a request to this scanner by default, so that the scanner
	// says what it was waiting for before its caller gives up.
	DefaultScanTimeout = 25 * time.Minute
	// DefaultPollInterval is the default of Config.PollInterval.
	DefaultPollInterval = 30 * time.Second
	// DefaultRequestsPerSecond is the default of RateLimit.RequestsPerSecond.
	DefaultRequestsPerSecond = 5
	// DefaultBurst is the default of RateLimit.Burst.
	DefaultBurst = 10
	// DefaultAutomatedCommentPattern is the one pattern Config.AutomatedCommentPatterns
	// holds by default: the description the BDBA extension of the former Open Delivery
	// Gear gave the triages it set on its own.
	DefaultAutomatedCommentPattern = "^auto-assessed as irrelevant based on cve-categorisation$"
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config configures the BDBA scanner service.
//
// Example:
//
//	type: bdba.scanner.config.ocm.software/v1alpha1
//	server:
//	  bindAddress: ":8080"
//	url: https://bdba.example.com
//	group: 42
//	maxConcurrentScans: 2
//	scanTimeout: 25m
//	pollInterval: 30s
//	rateLimit:
//	  requestsPerSecond: 5
//	  burst: 10
//	automatedCommentPatterns: ["^auto-assessed as irrelevant based on cve-categorisation$"]
//
// The API token is no part of this configuration: it is the property apiToken of the
// credentials that credentials.config.ocm.software holds for the consumer identity of
// type BDBA/v1 with the scheme, host name, port and path of url. TLS trust and
// connection timeouts for the BDBA host are configured in http.config.ocm.software.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=bdba.scanner.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=bdba.scanner.config.ocm.software
	Type runtime.Type `json:"type"`

	// Server configures the listener of the scanner service.
	Server *serverv1alpha1.Server `json:"server,omitzero"`

	// URL is the base URL of the BDBA server, for example https://bdba.example.com: what
	// its REST API (/api/…) is below. It is required.
	URL string `json:"url,omitempty"`

	// Group is the id of the BDBA group the scanner keeps its products in: what it
	// uploads goes there, and what it uploaded is looked up there. The API token needs
	// access to the group. It is required.
	// +ocm:jsonschema-gen:minimum=0
	Group int `json:"group,omitempty"`

	// MaxConcurrentScans is the number of scans the service runs at once; a further
	// request is answered 429. A scan uploads content and then mostly waits for BDBA;
	// the content it was sent stays in the temporary directory until it is done.
	// Default: 2.
	// +ocm:jsonschema-gen:minimum=0
	MaxConcurrentScans int `json:"maxConcurrentScans,omitempty"`

	// ScanTimeout bounds one scan request, the upload and the wait for BDBA to analyse
	// it included. A scan that is cut off by it is answered as timed out; repeating it
	// uploads nothing that BDBA holds already and goes on waiting. Default: 25m.
	ScanTimeout *typesv1.Duration `json:"scanTimeout,omitzero"`

	// PollInterval is how often the scanner asks BDBA whether an analysis is done.
	// Default: 30s.
	PollInterval *typesv1.Duration `json:"pollInterval,omitzero"`

	// RateLimit limits all requests of this process to BDBA. Default: 5 requests per
	// second with a burst of 10.
	RateLimit *RateLimit `json:"rateLimit,omitzero"`

	// AutomatedCommentPatterns are regular expressions (RE2). A triage whose description
	// matches one of them was set by automation, not by a person. A triage Open Delivery
	// Gear wrote itself (a description beginning with "[ODG]") is always one of those,
	// whatever is configured here. An empty list adds no pattern. Default:
	// ["^auto-assessed as irrelevant based on cve-categorisation$"].
	AutomatedCommentPatterns []string `json:"automatedCommentPatterns,omitempty"`
}

// RateLimit is a token bucket.
//
// +k8s:deepcopy-gen=true
type RateLimit struct {
	// RequestsPerSecond is the rate at which the bucket refills. Default: 5.
	// +ocm:jsonschema-gen:minimum=0
	RequestsPerSecond float64 `json:"requestsPerSecond,omitempty"`

	// Burst is the size of the bucket. Default: 10.
	// +ocm:jsonschema-gen:minimum=0
	Burst int `json:"burst,omitempty"`
}

// Validate checks the configuration as a whole: the URL and the group are required. A
// value of zero stands for "not configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. An entry that is going to be merged with others
// is not complete: it may name half of a key pair and leave the URL to another entry.
func (c *Config) validate(complete bool) error {
	errs := []error{c.Server.Validate(complete), c.validateURL(complete)}
	switch {
	case c.Group < 0:
		errs = append(errs, fmt.Errorf("invalid value for group: %d, must be the id of a BDBA group", c.Group))
	case c.Group == 0 && complete:
		errs = append(errs, errors.New("group is required: the id of the BDBA group the scanner keeps its products in"))
	}
	if c.MaxConcurrentScans < 0 {
		errs = append(errs, fmt.Errorf("invalid value for maxConcurrentScans: %d, must not be negative (0 means the default of %d)", c.MaxConcurrentScans, DefaultMaxConcurrentScans))
	}
	errs = append(errs,
		positive("scanTimeout", c.ScanTimeout),
		positive("pollInterval", c.PollInterval),
	)
	if limit := c.RateLimit; limit != nil {
		if limit.RequestsPerSecond < 0 {
			errs = append(errs, fmt.Errorf("invalid value for rateLimit.requestsPerSecond: %v, must not be negative (0 means the default of %d)", limit.RequestsPerSecond, DefaultRequestsPerSecond))
		}
		if limit.Burst < 0 {
			errs = append(errs, fmt.Errorf("invalid value for rateLimit.burst: %d, must not be negative (0 means the default of %d)", limit.Burst, DefaultBurst))
		}
	}
	for i, pattern := range c.AutomatedCommentPatterns {
		if _, err := regexp.Compile(pattern); err != nil {
			errs = append(errs, fmt.Errorf("invalid value for automatedCommentPatterns[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

// validateURL checks the URL of the BDBA server: an absolute http or https URL with a
// host and nothing but a path behind it.
func (c *Config) validateURL(complete bool) error {
	if c.URL == "" {
		if complete {
			return errors.New("url is required: the base URL of the BDBA server")
		}
		return nil
	}
	parsed, err := url.Parse(c.URL)
	switch {
	case err != nil:
		return fmt.Errorf("invalid value for url: %w", err)
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return fmt.Errorf("invalid value for url: %q, must be an http or https URL", c.URL)
	case parsed.Hostname() == "":
		return fmt.Errorf("invalid value for url: %q, must name a host", c.URL)
	case parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "":
		return fmt.Errorf("invalid value for url: %q, must be a base URL without user, query and fragment", c.URL)
	default:
		return nil
	}
}

// positive rejects a configured duration that is not positive.
func positive(name string, d *typesv1.Duration) error {
	if d != nil && time.Duration(*d) <= 0 {
		return fmt.Errorf("invalid value for %s: %s, must be positive", name, time.Duration(*d))
	}
	return nil
}

// LookupConfig validates every BDBA scanner configuration in cfg, merges them and
// applies the defaults.
//
// It fails unless the entries name the URL of the BDBA server and the group. In the
// result the server, every duration, the rate limit and the list of patterns are set;
// a list that is configured as empty stays empty.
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
				return nil, fmt.Errorf("failed to decode bdba scanner config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid bdba scanner config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// A key pair, the URL and the group may come from different entries: only the
	// merged configuration can be checked as a whole.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid bdba scanner config: %w", err)
	}
	merged.applyDefaults()
	return merged, nil
}

// applyDefaults sets every setting that is not configured to its default.
func (c *Config) applyDefaults() {
	c.Server = serverv1alpha1.WithDefaults(c.Server)
	c.URL = strings.TrimRight(c.URL, "/")
	if c.MaxConcurrentScans == 0 {
		c.MaxConcurrentScans = DefaultMaxConcurrentScans
	}
	if c.ScanTimeout == nil {
		c.ScanTimeout = typesv1.NewDuration(DefaultScanTimeout)
	}
	if c.PollInterval == nil {
		c.PollInterval = typesv1.NewDuration(DefaultPollInterval)
	}
	if c.RateLimit == nil {
		c.RateLimit = &RateLimit{}
	}
	if c.RateLimit.RequestsPerSecond == 0 {
		c.RateLimit.RequestsPerSecond = DefaultRequestsPerSecond
	}
	if c.RateLimit.Burst == 0 {
		c.RateLimit.Burst = DefaultBurst
	}
	if c.AutomatedCommentPatterns == nil {
		c.AutomatedCommentPatterns = []string{DefaultAutomatedCommentPattern}
	}
}

// Merge merges the provided configs into a single config. For every setting the last
// configured value wins; the two values of the rate limit are settings of their own,
// and the list of patterns is replaced as a whole, also by an empty one. No defaults
// are applied.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		merged.Server = serverv1alpha1.Merge(merged.Server, c.Server)
		if c.URL != "" {
			merged.URL = c.URL
		}
		if c.Group != 0 {
			merged.Group = c.Group
		}
		if c.MaxConcurrentScans != 0 {
			merged.MaxConcurrentScans = c.MaxConcurrentScans
		}
		if c.ScanTimeout != nil {
			merged.ScanTimeout = typesv1.NewDuration(time.Duration(*c.ScanTimeout))
		}
		if c.PollInterval != nil {
			merged.PollInterval = typesv1.NewDuration(time.Duration(*c.PollInterval))
		}
		if limit := c.RateLimit; limit != nil {
			if merged.RateLimit == nil {
				merged.RateLimit = &RateLimit{}
			}
			if limit.RequestsPerSecond != 0 {
				merged.RateLimit.RequestsPerSecond = limit.RequestsPerSecond
			}
			if limit.Burst != 0 {
				merged.RateLimit.Burst = limit.Burst
			}
		}
		if c.AutomatedCommentPatterns != nil {
			merged.AutomatedCommentPatterns = slices.Clone(c.AutomatedCommentPatterns)
		}
	}

	return merged
}
