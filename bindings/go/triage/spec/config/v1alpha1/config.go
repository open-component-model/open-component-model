package v1alpha1

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	// ConfigType defines the type identifier for triage configurations.
	ConfigType = "triage.config.ocm.software"
)

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config proposes a triage policy.
//
// Example:
//
//	type: triage.config.ocm.software/v1alpha1
//	findings:
//	  - type: finding/vulnerability
//	    categorisations:
//	      - id: NONE
//	        display_name: Not Exploitable / Accept
//	        value: 0
//	        rescoring: manual
//	      - id: HIGH
//	        display_name: High
//	        value: 4
//	        allowed_processing_time: 30d
//	        rescoring: manual
//	        selector:
//	          cve_score_range: { min: 7.0, max: 10.0 }
//	external_assessments:
//	  - source: blackduck
//	    statuses: { NOT_AFFECTED: not_affected, IGNORED: suppressed }
//	    accept:
//	      - { meaning: not_affected, automated: false }
//	writeback:
//	  - source: blackduck
//	    open: NEW
//	    statuses: { NONE: NOT_AFFECTED }
//
// The members are written in snake_case because findings is the findings configuration
// of odg-core as it is. Without findings the built-in configuration is proposed; without
// an entry for a source in external_assessments its built-in entry is. Without writeback
// no decision is written back to the source of a finding: there are no built-in
// entries.
//
// A configuration only proposes a policy. A service keeps the policy that is in force
// elsewhere and puts a proposed one in force on request.
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=triage.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=triage.config.ocm.software
	Type runtime.Type `json:"type"`

	// Findings is the list of finding configurations, one per finding type, in the
	// format of odg-core's findings configuration. See triage.FindingConfig.
	Findings jsontext.Value `json:"findings,omitempty"`

	// External is the list of external sources: how the assessments of sources that keep
	// a triage state of their own are read. See triage.ExternalSource.
	External jsontext.Value `json:"external_assessments,omitempty"`

	// Writeback is the list of sources decisions are written back to: which status of
	// a source a finding gets that is rescored the same way in every usage of its
	// artifact. See triage.WritebackSource.
	Writeback jsontext.Value `json:"writeback,omitempty"`
}

// Validate checks that the lists can be read and make a valid policy.
func (c *Config) Validate() error {
	_, err := c.Policy()
	return err
}

// FindingConfigs returns the finding configurations, validated and ready for use. It
// returns the built-in ones (triage.DefaultConfig) when the configuration has none.
func (c *Config) FindingConfigs() ([]triage.FindingConfig, error) {
	if c == nil || isEmptyList(c.Findings) {
		return triage.DefaultConfig(), nil
	}
	cfgs, err := triage.Load(bytes.NewReader(c.Findings))
	if err != nil {
		return nil, fmt.Errorf("invalid findings: %w", err)
	}
	return cfgs, nil
}

// ExternalAssessments returns the configured external sources. The built-in entry of a
// source that is not configured is added when the policy is made (triage.NewPolicy), so
// the result is empty for a configuration without any.
func (c *Config) ExternalAssessments() ([]triage.ExternalSource, error) {
	if c == nil || isEmptyList(c.External) {
		return nil, nil
	}
	var sources []triage.ExternalSource
	if err := json.Unmarshal(c.External, &sources); err != nil {
		return nil, fmt.Errorf("invalid external_assessments: %w", err)
	}
	var errs []error
	for i := range sources {
		errs = append(errs, sources[i].Validate())
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid external_assessments: %w", err)
	}
	return sources, nil
}

// WritebackSources returns the configured sources decisions are written back to, each
// checked by itself. That they name categorisations of the finding configurations is
// checked when the policy is made (Policy).
func (c *Config) WritebackSources() ([]triage.WritebackSource, error) {
	if c == nil || isEmptyList(c.Writeback) {
		return nil, nil
	}
	var sources []triage.WritebackSource
	if err := json.Unmarshal(c.Writeback, &sources); err != nil {
		return nil, fmt.Errorf("invalid writeback: %w", err)
	}
	var errs []error
	for i := range sources {
		errs = append(errs, sources[i].Validate())
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid writeback: %w", err)
	}
	return sources, nil
}

// Policy returns the triage policy the configuration proposes.
func (c *Config) Policy() (triage.Policy, error) {
	cfgs, err := c.FindingConfigs()
	if err != nil {
		return triage.Policy{}, err
	}
	external, err := c.ExternalAssessments()
	if err != nil {
		return triage.Policy{}, err
	}
	writeback, err := c.WritebackSources()
	if err != nil {
		return triage.Policy{}, err
	}
	return triage.NewPolicy(cfgs, external, triage.WithWriteback(writeback...))
}

// isEmptyList reports whether a member is missing, null or a list without entries.
func isEmptyList(value jsontext.Value) bool {
	if len(bytes.TrimSpace(value)) == 0 || value.Kind() == 'n' {
		return true
	}
	if value.Kind() != '[' {
		return false
	}
	var entries []jsontext.Value
	return json.Unmarshal(value, &entries) == nil && len(entries) == 0
}

// LookupConfig validates every triage configuration in cfg and merges them.
//
// It never returns nil without an error: without an entry, and for a nil cfg, the result
// is a configuration that proposes the built-in policy.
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
				return nil, fmt.Errorf("failed to decode triage config: %w", err)
			}
			if err := config.Validate(); err != nil {
				return nil, fmt.Errorf("invalid triage config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}
	return Merge(cfgs...), nil
}

// Merge merges the provided configs into a single config. The findings of the last
// config that has any win as a whole, and so do the external sources and the sources
// decisions are written back to: lists are not merged entry by entry, because a policy
// is proposed as one thing.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		if !isEmptyList(c.Findings) {
			merged.Findings = c.Findings
		}
		if !isEmptyList(c.External) {
			merged.External = c.External
		}
		if !isEmptyList(c.Writeback) {
			merged.Writeback = c.Writeback
		}
	}

	return merged
}
