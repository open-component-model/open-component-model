package v1alpha1

import "fmt"

// Fetch configures whether a scanner service fetches content itself when it is told
// where the content is instead of being sent it.
//
// A scanner that fetches needs a network path to the registries and servers content is
// kept at, which a scanner that is only sent content does not: enabling it is a
// decision about the deployment, and it is off unless configured. What the scanner is
// given to fetch with is a reference by digest and, where the content is not public, a
// bearer token that is short-lived and limited to reading that content; it is never
// given a login.
//
// TLS trust, timeouts and plain HTTP for the hosts content is fetched from are
// configured per host in http.config.ocm.software, like every other connection of the
// process.
//
// +k8s:deepcopy-gen=true
// +ocm:jsonschema-gen=true
type Fetch struct {
	// Enabled makes the scanner declare that it fetches content itself (the target kind
	// "reference" of the scanner contract). Default: false.
	Enabled *bool `json:"enabled,omitempty"`

	// MaxBytes bounds what the scanner fetches for one scan: every platform of an
	// artifact together. A scan of larger content fails. Default: 0, which is no
	// limit: the file system of the scanner is the bound, as for content it is sent.
	// +ocm:jsonschema-gen:minimum=0
	MaxBytes int64 `json:"maxBytes,omitempty"`
}

// IsEnabled reports whether fetching is configured on; nil is off.
func (f *Fetch) IsEnabled() bool {
	return f != nil && f.Enabled != nil && *f.Enabled
}

// Limit returns the configured bound in bytes, zero for none; nil has none.
func (f *Fetch) Limit() int64 {
	if f == nil {
		return 0
	}
	return f.MaxBytes
}

// Validate checks the settings; nil is valid. Errors name a setting by its path in the
// scanner configuration, "fetch.maxBytes" for example.
func (f *Fetch) Validate() error {
	if f != nil && f.MaxBytes < 0 {
		return fmt.Errorf("invalid value for fetch.maxBytes: %d, must not be negative (0 means no limit)", f.MaxBytes)
	}
	return nil
}

// Merge merges the settings of several configuration entries: for every setting the
// last configured value wins. The result is nil when no entry has a fetch section.
func Merge(sections ...*Fetch) *Fetch {
	var merged *Fetch
	for _, section := range sections {
		if section == nil {
			continue
		}
		if merged == nil {
			merged = new(Fetch)
		}
		if section.Enabled != nil {
			enabled := *section.Enabled
			merged.Enabled = &enabled
		}
		if section.MaxBytes != 0 {
			merged.MaxBytes = section.MaxBytes
		}
	}
	return merged
}
