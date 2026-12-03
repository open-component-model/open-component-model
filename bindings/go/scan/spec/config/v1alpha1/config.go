package v1alpha1

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// ConfigType defines the type identifier for scan configurations.
	ConfigType = "scan.config.ocm.software"
)

// Defaults LookupConfig applies to settings that are not configured.
const (
	// DefaultScannerConcurrency is the default of Scanner.Concurrency.
	DefaultScannerConcurrency = 4
	// DefaultScannerTimeout is the default of Scanner.Timeout.
	DefaultScannerTimeout = 15 * time.Minute
	// DefaultResolveConcurrency is the default of Config.ResolveConcurrency.
	DefaultResolveConcurrency = 2
	// DefaultResolveInterval is the default of Config.ResolveInterval.
	DefaultResolveInterval = time.Hour
	// DefaultHostRequestsPerSecond is the default of RateLimit.RequestsPerSecond.
	DefaultHostRequestsPerSecond = 5
	// DefaultHostBurst is the default of RateLimit.Burst.
	DefaultHostBurst = 20
	// DefaultLeaseDuration is the default of Config.LeaseDuration.
	DefaultLeaseDuration = 5 * time.Minute
	// DefaultMaxAttempts is the default of Config.MaxAttempts.
	DefaultMaxAttempts = 5
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// scannerName is a DNS-1123 label: scanner names are used as object names and host names.
var scannerName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Config configures which scanners exist and how scans are queued and dispatched.
//
// Example:
//
//	type: scan.config.ocm.software/v1alpha1
//	scanners:
//	  - name: trivy
//	    endpoint: http://trivy-scanner:8080
//	    concurrency: 4
//	    timeout: 15m
//	resolveConcurrency: 2
//	resolveInterval: 1h
//	hostRateLimit:
//	  requestsPerSecond: 5
//	  burst: 20
//	leaseDuration: 5m
//	maxAttempts: 5
//
// TLS trust, HTTP/2 and connection timeouts of scanner connections are configured per
// host in http.config.ocm.software, not here.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=scan.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=scan.config.ocm.software
	Type runtime.Type `json:"type"`

	// Scanners are the scanner services, identified by name.
	Scanners []Scanner `json:"scanners,omitempty"`

	// ResolveConcurrency is the number of workers per dispatcher process that determine
	// the digest of resources whose descriptor carries none. Default: 2.
	// +ocm:jsonschema-gen:minimum=0
	ResolveConcurrency int `json:"resolveConcurrency,omitempty"`

	// ResolveInterval is how often a scan policy is expanded again when it sets no
	// interval of its own. Default: 1h.
	ResolveInterval *typesv1.Duration `json:"resolveInterval,omitzero"`

	// HostRateLimit limits content downloads per registry host. The limit is shared by
	// all dispatcher processes. Default: 5 requests per second with a burst of 20.
	HostRateLimit *RateLimit `json:"hostRateLimit,omitzero"`

	// LeaseDuration is how long a claimed task stays with its worker without a
	// heartbeat. Default: 5m.
	LeaseDuration *typesv1.Duration `json:"leaseDuration,omitzero"`

	// MaxAttempts is the number of failed attempts after which a task is not retried.
	// Default: 5.
	// +ocm:jsonschema-gen:minimum=0
	MaxAttempts int `json:"maxAttempts,omitempty"`
}

// Scanner configures one scanner service.
//
// +k8s:deepcopy-gen=true
type Scanner struct {
	// Name identifies the scanner. It is the datasource of its findings and must be a
	// DNS-1123 label (lower case letters, digits and "-", at most 63 characters).
	Name string `json:"name"`

	// Endpoint is the http:// or https:// base URL of the scanner service. Without one
	// the entry names a scanner that only pushes: the name reports are accepted under
	// from a tool the service never asks (see PushOnly). Such an entry has a name and
	// nothing else.
	Endpoint string `json:"endpoint,omitempty"`

	// Concurrency is the number of scans in flight per dispatcher process. Default: 4.
	// +ocm:jsonschema-gen:minimum=0
	Concurrency int `json:"concurrency,omitempty"`

	// Timeout bounds one scan request. One request covers every platform of the
	// artifact. Default: 15m.
	Timeout *typesv1.Duration `json:"timeout,omitzero"`

	// SBOMFrom names the scanner whose stored SBOMs this scanner is given instead of
	// content. It is meant for scanners that accept only SBOMs. The named scanner must
	// scan content itself: it cannot have an sbomFrom of its own.
	SBOMFrom string `json:"sbomFrom,omitempty"`

	// ResyncInterval is how often every tracked artifact is read again from the scanner.
	// It is meant for scanners that do not announce when their findings change.
	// Default: 0, which means never.
	ResyncInterval *typesv1.Duration `json:"resyncInterval,omitzero"`

	// Writeback says whether triage decisions are written back to the source of the
	// scanner's findings. They are only when it is set, the scanner declares that it
	// writes assessments back, and the triage policy in force maps decisions to
	// statuses of the source. Default: false.
	Writeback bool `json:"writeback,omitempty"`

	// Fetch says how the content of an artifact gets to the scanner: "content" (the
	// default) hands the scanner the content, downloaded by the caller; "reference"
	// tells the scanner where the content is and has it fetch it itself, where that is
	// possible, and hands it the content where it is not. A reference is handed out
	// only to a scanner that declares that it fetches, for content its tenant may
	// read, and with a credential that is short-lived and limited to reading that
	// content, or with none for content that is public.
	// +ocm:jsonschema-gen:enum=content,reference
	Fetch string `json:"fetch,omitempty"`
}

// The values of Scanner.Fetch.
const (
	// FetchContent hands a scanner the content of an artifact. It is the default.
	FetchContent = "content"
	// FetchReference tells a scanner where the content of an artifact is, where that
	// is possible.
	FetchReference = "reference"
)

// FetchesByReference reports whether the scanner is configured to be told where
// content is (FetchReference) instead of being handed it.
func (s *Scanner) FetchesByReference() bool {
	return s.Fetch == FetchReference
}

// RateLimit is a token bucket.
//
// +k8s:deepcopy-gen=true
type RateLimit struct {
	// RequestsPerSecond is the rate at which the bucket refills. Default: 5.
	// +ocm:jsonschema-gen:minimum=0
	RequestsPerSecond float64 `json:"requestsPerSecond,omitempty"`

	// Burst is the size of the bucket. Default: 20.
	// +ocm:jsonschema-gen:minimum=0
	Burst int `json:"burst,omitempty"`
}

// Validate checks the configuration as a whole. A value of zero stands for "not
// configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. Without references, a scanner may name a scanner in
// sbomFrom that is not part of this configuration, as an entry that is going to be
// merged with others may.
func (c *Config) validate(references bool) error {
	var errs []error
	names := make(map[string]struct{}, len(c.Scanners))
	for i := range c.Scanners {
		s := &c.Scanners[i]
		if err := s.validate(); err != nil {
			errs = append(errs, fmt.Errorf("scanners[%d]: %w", i, err))
			continue
		}
		if _, ok := names[s.Name]; ok {
			errs = append(errs, fmt.Errorf("scanners[%d]: duplicate scanner name %q", i, s.Name))
		}
		names[s.Name] = struct{}{}
	}
	if references {
		for i := range c.Scanners {
			s := &c.Scanners[i]
			if s.SBOMFrom == "" {
				continue
			}
			from, ok := c.Scanner(s.SBOMFrom)
			if ok && from.SBOMFrom != "" {
				// The named scanner must take content itself: in a chain, and all the more
				// in a cycle, nobody would ever produce the SBOMs the others wait for.
				errs = append(errs, fmt.Errorf("scanners[%d]: sbomFrom %q of scanner %q names a scanner that has an sbomFrom itself (%q): it must name a scanner that scans content",
					i, s.SBOMFrom, s.Name, from.SBOMFrom))
			}
			if ok && from.PushOnly() {
				errs = append(errs, fmt.Errorf("scanners[%d]: sbomFrom %q of scanner %q names a scanner without endpoint, which only pushes reports and stores no SBOMs to hand on",
					i, s.SBOMFrom, s.Name))
			}
			if !ok {
				errs = append(errs, fmt.Errorf("scanners[%d]: sbomFrom %q of scanner %q is not a configured scanner", i, s.SBOMFrom, s.Name))
			}
		}
	}

	if c.ResolveConcurrency < 0 {
		errs = append(errs, fmt.Errorf("invalid value for resolveConcurrency: %d, must not be negative (0 means the default of %d)", c.ResolveConcurrency, DefaultResolveConcurrency))
	}
	if c.MaxAttempts < 0 {
		errs = append(errs, fmt.Errorf("invalid value for maxAttempts: %d, must not be negative (0 means the default of %d)", c.MaxAttempts, DefaultMaxAttempts))
	}
	errs = append(errs,
		positive("resolveInterval", c.ResolveInterval),
		positive("leaseDuration", c.LeaseDuration),
	)
	if limit := c.HostRateLimit; limit != nil {
		if limit.RequestsPerSecond < 0 {
			errs = append(errs, fmt.Errorf("invalid value for hostRateLimit.requestsPerSecond: %v, must not be negative (0 means the default of %v)", limit.RequestsPerSecond, DefaultHostRequestsPerSecond))
		}
		if limit.Burst < 0 {
			errs = append(errs, fmt.Errorf("invalid value for hostRateLimit.burst: %d, must not be negative (0 means the default of %d)", limit.Burst, DefaultHostBurst))
		}
	}
	return errors.Join(errs...)
}

func (s *Scanner) validate() error {
	if !scannerName.MatchString(s.Name) {
		return fmt.Errorf("invalid scanner name %q: must be a DNS-1123 label (lower case letters, digits and '-', at most 63 characters)", s.Name)
	}
	var errs []error
	if s.PushOnly() {
		// Nothing is ever asked of it: what configures asking has no meaning.
		if s.Concurrency != 0 || s.Timeout != nil || s.SBOMFrom != "" || s.ResyncInterval != nil || s.Writeback {
			errs = append(errs, errors.New("a scanner without endpoint only pushes reports and is never asked: "+
				"concurrency, timeout, sbomFrom, resyncInterval and writeback cannot be set for it"))
		}
	} else if endpoint, err := url.Parse(s.Endpoint); err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		errs = append(errs, fmt.Errorf("invalid endpoint %q: must be an http:// or https:// URL", s.Endpoint))
	}
	if s.Concurrency < 0 {
		errs = append(errs, fmt.Errorf("invalid value for concurrency: %d, must not be negative (0 means the default of %d)", s.Concurrency, DefaultScannerConcurrency))
	}
	errs = append(errs, positive("timeout", s.Timeout))
	if s.ResyncInterval != nil && time.Duration(*s.ResyncInterval) < 0 {
		errs = append(errs, fmt.Errorf("invalid value for resyncInterval: %s, must be zero or positive", time.Duration(*s.ResyncInterval)))
	}
	if s.SBOMFrom == s.Name {
		errs = append(errs, errors.New("sbomFrom must name another scanner"))
	}
	switch {
	case s.Fetch != "" && s.Fetch != FetchContent && s.Fetch != FetchReference:
		errs = append(errs, fmt.Errorf("invalid value for fetch: %q, must be %q or %q", s.Fetch, FetchContent, FetchReference))
	case s.Fetch == FetchReference && s.Endpoint == "":
		errs = append(errs, fmt.Errorf("fetch %q needs an endpoint: a scanner that is not asked is told nothing", FetchReference))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("scanner %q: %w", s.Name, err)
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

// PushOnly reports whether the entry names a scanner that only pushes: it has no
// endpoint. The service accepts the reports a tool pushes under that name, never asks
// it for a scan or for what it can do, and counts it for nothing that is about scanners
// it asks.
func (s *Scanner) PushOnly() bool {
	return s.Endpoint == ""
}

// Scanner returns the scanner with the given name.
func (c *Config) Scanner(name string) (Scanner, bool) {
	if c == nil {
		return Scanner{}, false
	}
	if i := slices.IndexFunc(c.Scanners, func(s Scanner) bool { return s.Name == name }); i >= 0 {
		return c.Scanners[i], true
	}
	return Scanner{}, false
}

// LookupConfig merges every scan configuration in cfg, validates the result and applies
// the defaults.
//
// It never returns nil without an error: without an entry, and for a nil cfg, the result
// is the default configuration, which has no scanners. In the result every duration and
// the host rate limit are set.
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
				return nil, fmt.Errorf("failed to decode scan config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid scan config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// What a scanner refers to may come from another entry: only the merged
	// configuration can be checked for it.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scan config: %w", err)
	}
	merged.applyDefaults()
	return merged, nil
}

// Merge merges the provided configs into a single config. Scanners are merged by name:
// a later scanner replaces an earlier one of the same name as a whole. For every other
// setting the last configured value wins.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		for _, s := range c.Scanners {
			if i := slices.IndexFunc(merged.Scanners, func(m Scanner) bool { return m.Name == s.Name }); i >= 0 {
				merged.Scanners[i] = s
			} else {
				merged.Scanners = append(merged.Scanners, s)
			}
		}
		if c.ResolveConcurrency != 0 {
			merged.ResolveConcurrency = c.ResolveConcurrency
		}
		if c.ResolveInterval != nil {
			merged.ResolveInterval = c.ResolveInterval
		}
		if c.HostRateLimit != nil {
			if merged.HostRateLimit == nil {
				merged.HostRateLimit = new(RateLimit)
			}
			if c.HostRateLimit.RequestsPerSecond != 0 {
				merged.HostRateLimit.RequestsPerSecond = c.HostRateLimit.RequestsPerSecond
			}
			if c.HostRateLimit.Burst != 0 {
				merged.HostRateLimit.Burst = c.HostRateLimit.Burst
			}
		}
		if c.LeaseDuration != nil {
			merged.LeaseDuration = c.LeaseDuration
		}
		if c.MaxAttempts != 0 {
			merged.MaxAttempts = c.MaxAttempts
		}
	}

	return merged
}

// applyDefaults sets what is not configured to its default.
func (c *Config) applyDefaults() {
	for i := range c.Scanners {
		s := &c.Scanners[i]
		if s.PushOnly() {
			// Nothing is asked of it: it has nothing to default.
			continue
		}
		if s.Concurrency == 0 {
			s.Concurrency = DefaultScannerConcurrency
		}
		if s.Timeout == nil {
			s.Timeout = typesv1.NewDuration(DefaultScannerTimeout)
		}
		if s.ResyncInterval == nil {
			s.ResyncInterval = typesv1.NewDuration(0)
		}
	}
	if c.ResolveConcurrency == 0 {
		c.ResolveConcurrency = DefaultResolveConcurrency
	}
	if c.ResolveInterval == nil {
		c.ResolveInterval = typesv1.NewDuration(DefaultResolveInterval)
	}
	if c.HostRateLimit == nil {
		c.HostRateLimit = new(RateLimit)
	}
	if c.HostRateLimit.RequestsPerSecond == 0 {
		c.HostRateLimit.RequestsPerSecond = DefaultHostRequestsPerSecond
	}
	if c.HostRateLimit.Burst == 0 {
		c.HostRateLimit.Burst = DefaultHostBurst
	}
	if c.LeaseDuration == nil {
		c.LeaseDuration = typesv1.NewDuration(DefaultLeaseDuration)
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
}
