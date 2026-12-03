package v1alpha1

import (
	"errors"
	"fmt"
	"maps"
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
	// ConfigType defines the type identifier for Black Duck scanner configurations.
	ConfigType = "blackduck.scanner.config.ocm.software"
)

// Defaults LookupConfig applies to settings that are not configured. The defaults of
// the server settings are those of the server package.
const (
	// DefaultProjectName is the default of Config.ProjectName.
	DefaultProjectName = "odg"
	// DefaultMaxConcurrentScans is the default of Config.MaxConcurrentScans.
	DefaultMaxConcurrentScans = 4
	// DefaultScanTimeout is the default of Config.ScanTimeout. It is below the half
	// hour the service gives a request to this scanner by default, so that the scanner
	// says what it was waiting for before its caller gives up.
	DefaultScanTimeout = 25 * time.Minute
	// DefaultPollInterval is the default of Config.PollInterval.
	DefaultPollInterval = 30 * time.Second
	// DefaultFeedOverlap is the default of Config.FeedOverlap.
	DefaultFeedOverlap = 10 * time.Minute
	// DefaultRequestsPerSecond is the default of RateLimit.RequestsPerSecond.
	DefaultRequestsPerSecond = 5
	// DefaultBurst is the default of RateLimit.Burst.
	DefaultBurst = 10
	// DefaultAutomatedCommentPattern is the one pattern Config.AutomatedCommentPatterns
	// holds by default: the comment Black Duck writes when its security advisories
	// remediate a vulnerability on their own.
	DefaultAutomatedCommentPattern = "^BDSA Auto-remediated:"
	// DefaultSystemUser is the one user Config.SystemUsers holds by default: the user
	// Black Duck acts as itself.
	DefaultSystemUser = "blackduck_system"
	// DefaultReport is the default of Config.Report.
	DefaultReport = ReportCycloneDX16
	// DefaultReportTimeout is the default of Config.ReportTimeout.
	DefaultReportTimeout = 5 * time.Minute
	// DefaultJustifiedStatus and DefaultJustification are the one entry
	// Config.Justifications holds by default: Black Duck wants a justification with the
	// status "known not affected", and of those it knows this one claims least.
	DefaultJustifiedStatus = "NOT_AFFECTED"
	DefaultJustification   = "NOT_CONTROLLED"
)

// The values of Config.Report: the CycloneDX SBOM reports Black Duck writes, by the
// version of the specification, and none at all.
const (
	ReportCycloneDX14 = "CYCLONEDX_14"
	ReportCycloneDX15 = "CYCLONEDX_15"
	ReportCycloneDX16 = "CYCLONEDX_16"
	ReportNone        = "none"
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config configures the Black Duck scanner service.
//
// Example:
//
//	type: blackduck.scanner.config.ocm.software/v1alpha1
//	server:
//	  bindAddress: ":8080"
//	url: https://blackduck.example.com
//	projectName: odg
//	maxConcurrentScans: 4
//	scanTimeout: 25m
//	pollInterval: 30s
//	feedOverlap: 10m
//	rateLimit:
//	  requestsPerSecond: 5
//	  burst: 10
//	automatedCommentPatterns: ["^BDSA Auto-remediated:"]
//	systemUsers: [blackduck_system]
//	report: CYCLONEDX_16
//	reportTimeout: 5m
//	justifications:
//	  NOT_AFFECTED: NOT_CONTROLLED
//
// The API token is no part of this configuration: it is the property apiToken of the
// credentials that credentials.config.ocm.software holds for the consumer identity of
// type BlackDuck/v1 with the scheme, host name, port and path of url. TLS trust and
// connection timeouts for the Black Duck host are configured in
// http.config.ocm.software.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=blackduck.scanner.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=blackduck.scanner.config.ocm.software
	Type runtime.Type `json:"type"`

	// Server configures the listener of the scanner service.
	Server *serverv1alpha1.Server `json:"server,omitzero"`

	// URL is the base URL of the Black Duck server, for example
	// https://blackduck.example.com. It is required.
	URL string `json:"url,omitempty"`

	// ProjectName is the name of the one Black Duck project the scanner keeps everything
	// in: every artifact is a version of it, named by the hexadecimal digest of the
	// artifact. The project is created by the first import. Default: odg.
	ProjectName string `json:"projectName,omitempty"`

	// MaxConcurrentScans is the number of scans the service runs at once; a further
	// request is answered 429. A scan mostly waits for Black Duck. Default: 4.
	// +ocm:jsonschema-gen:minimum=0
	MaxConcurrentScans int `json:"maxConcurrentScans,omitempty"`

	// ScanTimeout bounds one scan request, the wait for Black Duck to process an import
	// included. A scan that is cut off by it is answered as timed out; repeating it
	// imports nothing again and goes on waiting. Default: 25m.
	ScanTimeout *typesv1.Duration `json:"scanTimeout,omitzero"`

	// PollInterval is how often the scanner asks Black Duck whether an import has been
	// processed. Default: 30s.
	PollInterval *typesv1.Duration `json:"pollInterval,omitzero"`

	// FeedOverlap is how far before its cursor the change feed reads notifications
	// again, for notifications that became visible late. 0s reads none again.
	// Default: 10m.
	FeedOverlap *typesv1.Duration `json:"feedOverlap,omitzero"`

	// RateLimit limits all requests of this process to Black Duck. Default: 5 requests
	// per second with a burst of 10.
	RateLimit *RateLimit `json:"rateLimit,omitzero"`

	// AutomatedCommentPatterns are regular expressions (RE2). A remediation whose
	// comment matches one of them was set by Black Duck's automation, not by a person.
	// An empty list matches no comment. Default: ["^BDSA Auto-remediated:"].
	AutomatedCommentPatterns []string `json:"automatedCommentPatterns,omitempty"`

	// SystemUsers are the names of the users Black Duck's automation acts as. A
	// remediation last updated by one of them was not set by a person. An empty list
	// names none. Default: [blackduck_system].
	//
	// A remediation whose comment begins with "[ODG]" was written by Open Delivery Gear
	// and is never taken for the decision of a person, whatever these two lists say.
	SystemUsers []string `json:"systemUsers,omitempty"`

	// Report is the SBOM report the scanner reads the rating of a vulnerability from
	// (score, severity, CVSS vector), its description and its advisories: the CycloneDX
	// report of Black Duck in the named version of the specification, or none. Which
	// vulnerabilities an artifact has, and their remediation, is always read from the
	// list of vulnerable components, which is also all that is read when the report is
	// none, when Black Duck cannot write it and for what it leaves out.
	// Default: CYCLONEDX_16.
	// +ocm:jsonschema-gen:enum=CYCLONEDX_14,CYCLONEDX_15,CYCLONEDX_16,none
	Report string `json:"report,omitempty"`

	// ReportTimeout is how long a scan waits for Black Duck to write the report before
	// it goes on without it. Default: 5m.
	ReportTimeout *typesv1.Duration `json:"reportTimeout,omitzero"`

	// Justifications names, by remediation status, the justification the scanner sends
	// with a status it writes back to Black Duck: Black Duck wants one with NOT_AFFECTED
	// (NO_COMPONENT, NO_CODE, NOT_CONTROLLED, NOT_EXECUTED or ALREADY_MITIGATED) and with
	// AFFECTED (MITIGATION, NO_FIX_PLANNED, NONE_AVAILABLE, VENDOR_FIX or WORKAROUND). A
	// status without an entry is written without one. An empty map names none.
	// Default: {NOT_AFFECTED: NOT_CONTROLLED}.
	Justifications map[string]string `json:"justifications,omitempty"`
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

// Validate checks the configuration as a whole: the URL is required. A value of zero
// stands for "not configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. An entry that is going to be merged with others
// is not complete: it may name half of a key pair and leave the URL to another entry.
func (c *Config) validate(complete bool) error {
	errs := []error{c.Server.Validate(complete), c.validateURL(complete)}
	if c.ProjectName != strings.TrimSpace(c.ProjectName) {
		errs = append(errs, fmt.Errorf("invalid value for projectName: %q, must not begin or end with white space", c.ProjectName))
	}
	if c.MaxConcurrentScans < 0 {
		errs = append(errs, fmt.Errorf("invalid value for maxConcurrentScans: %d, must not be negative (0 means the default of %d)", c.MaxConcurrentScans, DefaultMaxConcurrentScans))
	}
	errs = append(errs,
		positive("scanTimeout", c.ScanTimeout),
		positive("pollInterval", c.PollInterval),
		positive("reportTimeout", c.ReportTimeout),
	)
	if c.FeedOverlap != nil && time.Duration(*c.FeedOverlap) < 0 {
		errs = append(errs, fmt.Errorf("invalid value for feedOverlap: %s, must not be negative", time.Duration(*c.FeedOverlap)))
	}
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
	for i, user := range c.SystemUsers {
		if user == "" {
			errs = append(errs, fmt.Errorf("invalid value for systemUsers[%d]: a user has a name", i))
		}
	}
	switch c.Report {
	case "", ReportCycloneDX14, ReportCycloneDX15, ReportCycloneDX16, ReportNone:
	default:
		errs = append(errs, fmt.Errorf("invalid value for report: %q, must be one of %s, %s, %s or %s",
			c.Report, ReportCycloneDX14, ReportCycloneDX15, ReportCycloneDX16, ReportNone))
	}
	for status, justification := range c.Justifications {
		if status == "" || justification == "" {
			errs = append(errs, fmt.Errorf("invalid value for justifications: %q: %q, a status and its justification are both named", status, justification))
		}
	}
	return errors.Join(errs...)
}

// validateURL checks the URL of the Black Duck server: an absolute http or https URL
// with a host and nothing but a path behind it.
func (c *Config) validateURL(complete bool) error {
	if c.URL == "" {
		if complete {
			return errors.New("url is required: the base URL of the Black Duck server")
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

// LookupConfig validates every Black Duck scanner configuration in cfg, merges them and
// applies the defaults.
//
// It fails unless an entry names the URL of the Black Duck server. In the result the
// server, every duration, the rate limit, the report, both lists and the justifications
// are set; a list or map that is configured as empty stays empty.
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
				return nil, fmt.Errorf("failed to decode blackduck scanner config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid blackduck scanner config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// A key pair and the URL may come from different entries: only the merged
	// configuration can be checked as a whole.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid blackduck scanner config: %w", err)
	}
	merged.applyDefaults()
	return merged, nil
}

// applyDefaults sets every setting that is not configured to its default.
func (c *Config) applyDefaults() {
	c.Server = serverv1alpha1.WithDefaults(c.Server)
	c.URL = strings.TrimRight(c.URL, "/")
	if c.ProjectName == "" {
		c.ProjectName = DefaultProjectName
	}
	if c.MaxConcurrentScans == 0 {
		c.MaxConcurrentScans = DefaultMaxConcurrentScans
	}
	if c.ScanTimeout == nil {
		c.ScanTimeout = typesv1.NewDuration(DefaultScanTimeout)
	}
	if c.PollInterval == nil {
		c.PollInterval = typesv1.NewDuration(DefaultPollInterval)
	}
	if c.FeedOverlap == nil {
		c.FeedOverlap = typesv1.NewDuration(DefaultFeedOverlap)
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
	if c.SystemUsers == nil {
		c.SystemUsers = []string{DefaultSystemUser}
	}
	if c.Report == "" {
		c.Report = DefaultReport
	}
	if c.ReportTimeout == nil {
		c.ReportTimeout = typesv1.NewDuration(DefaultReportTimeout)
	}
	if c.Justifications == nil {
		c.Justifications = map[string]string{DefaultJustifiedStatus: DefaultJustification}
	}
}

// Merge merges the provided configs into a single config. For every setting the last
// configured value wins; the two values of the rate limit are settings of their own,
// and a list or map is replaced as a whole, also by an empty one. No defaults are
// applied.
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
		if c.ProjectName != "" {
			merged.ProjectName = c.ProjectName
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
		if c.FeedOverlap != nil {
			merged.FeedOverlap = typesv1.NewDuration(time.Duration(*c.FeedOverlap))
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
		if c.SystemUsers != nil {
			merged.SystemUsers = slices.Clone(c.SystemUsers)
		}
		if c.Report != "" {
			merged.Report = c.Report
		}
		if c.ReportTimeout != nil {
			merged.ReportTimeout = typesv1.NewDuration(time.Duration(*c.ReportTimeout))
		}
		if c.Justifications != nil {
			merged.Justifications = maps.Clone(c.Justifications)
		}
	}

	return merged
}
