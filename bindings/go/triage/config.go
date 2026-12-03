package triage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	_ "embed"

	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Finding types the configuration and the key rules know by name. A finding may be of any
// other type as well; it is then identified by the "key" member of its data.
const (
	FindingTypeCodeQL    scan.FindingType = "finding/codeql"
	FindingTypeCrypto    scan.FindingType = "finding/crypto"
	FindingTypeDiki      scan.FindingType = "finding/diki"
	FindingTypeFalco     scan.FindingType = "finding/falco"
	FindingTypeGHAS      scan.FindingType = "finding/ghas"
	FindingTypeInventory scan.FindingType = "finding/inventory"
	FindingTypeIP        scan.FindingType = "finding/ip"
	FindingTypeKyverno   scan.FindingType = "finding/kyverno"
	FindingTypeLicense                    = scan.FindingTypeLicense
	FindingTypeMalware                    = scan.FindingTypeMalware
	FindingTypeOSID      scan.FindingType = "finding/osid"
	FindingTypeSAST      scan.FindingType = "finding/sast"
)

// setToPrefix starts an operation that sets a categorisation instead of moving along an
// order: "set-to-<categorisation id>". Categorisation ids must not start with it.
const setToPrefix = "set-to-"

// ErrSharedConfigReference is matched by the error Load returns for a finding
// configuration that refers to a shared configuration ({cfg_name, ref}) instead of
// spelling out its categorisations or its rescoring rule set.
var ErrSharedConfigReference = errors.New("shared cfg references are not supported")

//go:embed defaults.yaml
var defaultsYAML []byte

// RescoringMode says who may rescore a finding to a categorisation.
type RescoringMode string

const (
	// RescoringManual allows a person to choose the categorisation.
	RescoringManual RescoringMode = "manual"
	// RescoringAutomatic allows a rescoring rule set to choose the categorisation.
	RescoringAutomatic RescoringMode = "automatic"
)

// RescoringModes is a list of rescoring modes. In a configuration it may be written as a
// single mode or as a list; it is written back as a list.
type RescoringModes []RescoringMode

// UnmarshalJSONFrom reads a single mode, a list of modes or null.
func (m *RescoringModes) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	modes, err := unmarshalOneOrMany[RescoringMode](dec)
	*m = modes
	return err
}

// ScoreRange is a range of CVSS scores. Both ends are part of it.
type ScoreRange struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Selector says which findings belong to a categorisation.
//
// Two kinds are interpreted: CVEScoreRange for vulnerabilities and LicenseNames for
// licences. Selectors of every other kind (odg-core has one per finding type) are kept in
// Other so that a configuration is written back as it was read; findings of those types
// are categorised by the severity their source reports.
type Selector struct {
	// CVEScoreRange selects vulnerabilities by their CVSS score.
	CVEScoreRange *ScoreRange `json:"cve_score_range,omitempty"`
	// LicenseNames selects licences by name. Each entry is a regular expression that has
	// to match the whole name; letter case is ignored.
	LicenseNames []string `json:"license_names,omitempty"`
	// Other holds the members of selector kinds that are not interpreted.
	Other map[string]any `json:",embed"`

	// licenseNames is LicenseNames compiled, set by FindingConfig.Validate.
	licenseNames []*regexp.Regexp
}

// Categorisation is one of the categories a finding of a type can be in, for example
// "HIGH" for vulnerabilities.
type Categorisation struct {
	// ID identifies the categorisation. It is stored with assessments and rescorings and
	// must therefore never change its meaning.
	ID string `json:"id"`
	// DisplayName is what a person is shown.
	DisplayName string `json:"display_name"`
	// Value orders categorisations by how severe they are, across finding types. Zero
	// means a finding needs no attention (anymore).
	Value int `json:"value"`
	// AllowedProcessingTime is how long after its discovery a finding of this
	// categorisation may stay unassessed.
	AllowedProcessingTime APT `json:"allowed_processing_time"`
	// Rescoring says who may rescore a finding to this categorisation. Empty: nobody.
	Rescoring RescoringModes `json:"rescoring"`
	// Selector says which findings are of this categorisation as their source reports
	// them. Nil: none; the categorisation is only reached by rescoring.
	Selector *Selector `json:"selector"`
}

// UnmarshalJSONFrom reads a categorisation. Its value has to be given: one that is left
// out by mistake would otherwise say that findings need no attention. A categorisation
// without display name is shown by its id.
func (c *Categorisation) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	var probe struct {
		ID    string         `json:"id"`
		Value jsontext.Value `json:"value"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return err
	}
	if probe.Value == nil || probe.Value.Kind() == 'n' {
		return fmt.Errorf("categorisation %q: value is required", probe.ID)
	}

	// plain has the members of Categorisation without its methods.
	type plain Categorisation
	var categorisation plain
	if err := json.Unmarshal(raw, &categorisation, dec.Options()); err != nil {
		return err
	}
	*c = Categorisation(categorisation)
	if c.DisplayName == "" {
		c.DisplayName = c.ID
	}
	return nil
}

// AllowsRescoring reports whether a finding may be rescored to the categorisation in the
// given mode.
func (c *Categorisation) AllowsRescoring(mode RescoringMode) bool {
	return slices.Contains(c.Rescoring, mode)
}

// ReuseDiscoveryDate says whether a finding that shows up again, in another version of
// the same resource, keeps the date it was first discovered at.
type ReuseDiscoveryDate struct {
	// Enabled is true unless a configuration says otherwise.
	Enabled bool `json:"enabled"`
}

// FindingConfig configures the triage of one finding type. Its JSON form is the one of an
// entry of odg-core's findings configuration.
//
// A FindingConfig read by Load, DefaultConfig or ParsePolicy is ready for use. One that
// is built or changed in code has to pass Validate before it is used.
type FindingConfig struct {
	// Type is the finding type the configuration is for.
	Type scan.FindingType `json:"type"`
	// Categorisations are the categories of the type. Their order matters: a finding
	// gets the first categorisation whose selector matches it.
	Categorisations []Categorisation `json:"categorisations"`
	// Filter restricts the resources the type is assessed for. Empty: all.
	Filter []ResourceFilter `json:"filter"`
	// RescoringRuleSet proposes rescorings from the risk profile of a resource. Nil: none.
	RescoringRuleSet *RuleSet `json:"rescoring_ruleset"`
	// DefaultScope is the scope a new rescoring is given unless its author chooses one.
	// Default: ScopeArtefact.
	DefaultScope Scope `json:"default_scope"`
	// ReuseDiscoveryDate says whether discovery dates carry over between the versions of
	// a resource. Default: enabled.
	ReuseDiscoveryDate ReuseDiscoveryDate `json:"reuse_discovery_date"`
	// Extra holds members this package does not interpret, for example the "issues"
	// settings of odg-core, so that a configuration is written back as it was read.
	Extra map[string]any `json:",embed"`
}

// UnmarshalJSONFrom reads a finding configuration, applying the defaults and rejecting
// references to shared configurations.
func (c *FindingConfig) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	var probe struct {
		Categorisations  jsontext.Value `json:"categorisations"`
		RescoringRuleSet jsontext.Value `json:"rescoring_ruleset"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return err
	}
	if probe.Categorisations.Kind() == '{' {
		return fmt.Errorf("%w; inline the categorisations", ErrSharedConfigReference)
	}
	if probe.RescoringRuleSet.Kind() == '{' {
		var reference struct {
			Name    jsontext.Value `json:"cfg_name"`
			Address jsontext.Value `json:"ref"`
		}
		if err := json.Unmarshal(probe.RescoringRuleSet, &reference); err != nil {
			return err
		}
		if reference.Name != nil || reference.Address != nil {
			return fmt.Errorf("%w; inline the rescoring ruleset", ErrSharedConfigReference)
		}
	}

	// plain has the members of FindingConfig without its methods.
	type plain FindingConfig
	cfg := plain{
		DefaultScope:       ScopeArtefact,
		ReuseDiscoveryDate: ReuseDiscoveryDate{Enabled: true},
	}
	if err := json.Unmarshal(raw, &cfg, dec.Options()); err != nil {
		return err
	}
	*c = FindingConfig(cfg)
	if c.DefaultScope == "" {
		c.DefaultScope = ScopeArtefact
	}
	return nil
}

// Validate checks the configuration and prepares it for use: it compiles the regular
// expressions and the rescoring rule set. It has to be called again after the
// configuration was changed.
func (c *FindingConfig) Validate() error {
	if c.Type == "" {
		return errors.New("finding config without type")
	}
	if c.DefaultScope == "" {
		c.DefaultScope = ScopeArtefact
	}
	var errs []error
	if !c.DefaultScope.Valid() {
		errs = append(errs, fmt.Errorf("unknown default_scope %q", c.DefaultScope))
	}

	ids := make(map[string]struct{}, len(c.Categorisations))
	for i := range c.Categorisations {
		categorisation := &c.Categorisations[i]
		if err := c.validateCategorisation(categorisation); err != nil {
			errs = append(errs, fmt.Errorf("categorisation %q: %w", categorisation.ID, err))
		}
		if _, ok := ids[categorisation.ID]; ok {
			errs = append(errs, fmt.Errorf("duplicate categorisation id %q", categorisation.ID))
		}
		ids[categorisation.ID] = struct{}{}
	}
	if c.Type == scan.FindingTypeVulnerability {
		if _, ok := c.NoneCategorisation(); !ok {
			errs = append(errs, errors.New("there must be a categorisation with value 0 to express that a finding is not relevant anymore"))
		}
	}

	for i := range c.Filter {
		if err := c.Filter[i].compile(); err != nil {
			errs = append(errs, fmt.Errorf("filter[%d]: %w", i, err))
		}
	}
	if c.RescoringRuleSet != nil {
		if err := c.RescoringRuleSet.compile(ids); err != nil {
			errs = append(errs, fmt.Errorf("rescoring ruleset %q: %w", c.RescoringRuleSet.Name, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("finding config %q: %w", c.Type, err)
	}
	return nil
}

func (c *FindingConfig) validateCategorisation(categorisation *Categorisation) error {
	var errs []error
	if categorisation.ID == "" {
		errs = append(errs, errors.New("id is required"))
	}
	if strings.HasPrefix(categorisation.ID, setToPrefix) {
		errs = append(errs, fmt.Errorf("the prefix %q is reserved for operations of a rescoring ruleset", setToPrefix))
	}
	for _, mode := range categorisation.Rescoring {
		if mode != RescoringManual && mode != RescoringAutomatic {
			errs = append(errs, fmt.Errorf("unknown rescoring mode %q, must be %q or %q", mode, RescoringManual, RescoringAutomatic))
		}
	}
	if selector := categorisation.Selector; selector != nil {
		errs = append(errs, c.validateSelector(selector))
	}
	return errors.Join(errs...)
}

// validateSelector checks that a selector is of the kind its finding type is categorised
// by, and compiles it.
func (c *FindingConfig) validateSelector(selector *Selector) error {
	switch c.Type {
	case scan.FindingTypeVulnerability:
		if selector.CVEScoreRange == nil || len(selector.LicenseNames) > 0 || len(selector.Other) > 0 {
			return errors.New("the selector of a vulnerability categorisation must be a cve_score_range")
		}
		if selector.CVEScoreRange.Min > selector.CVEScoreRange.Max {
			return fmt.Errorf("invalid cve_score_range: min %v is greater than max %v", selector.CVEScoreRange.Min, selector.CVEScoreRange.Max)
		}
	case FindingTypeLicense:
		if selector.CVEScoreRange != nil || len(selector.LicenseNames) == 0 || len(selector.Other) > 0 {
			return errors.New("the selector of a licence categorisation must be license_names")
		}
	}
	names, err := compilePatterns(selector.LicenseNames)
	if err != nil {
		return fmt.Errorf("license_names: %w", err)
	}
	selector.licenseNames = names
	return nil
}

// NoneCategorisation returns the first categorisation with value 0: the one that says a
// finding is not relevant (anymore).
func (c *FindingConfig) NoneCategorisation() (*Categorisation, bool) {
	for i := range c.Categorisations {
		if c.Categorisations[i].Value == 0 {
			return &c.Categorisations[i], true
		}
	}
	return nil, false
}

// CategorisationByID returns the categorisation with the given id.
func (c *FindingConfig) CategorisationByID(id string) (*Categorisation, bool) {
	for i := range c.Categorisations {
		if c.Categorisations[i].ID == id {
			return &c.Categorisations[i], true
		}
	}
	return nil, false
}

// categorisationBySeverity returns the categorisation whose id equals a scanner's severity
// literal. Scanners spell severities in their own letter case, so the id that differs
// only in case is taken when none is equal.
func (c *FindingConfig) categorisationBySeverity(severity string) (*Categorisation, bool) {
	if categorisation, ok := c.CategorisationByID(severity); ok {
		return categorisation, true
	}
	for i := range c.Categorisations {
		if strings.EqualFold(c.Categorisations[i].ID, severity) {
			return &c.Categorisations[i], true
		}
	}
	return nil, false
}

// CategoriseScore returns the first categorisation whose CVSS score range contains score.
func (c *FindingConfig) CategoriseScore(score float64) (*Categorisation, bool) {
	for i := range c.Categorisations {
		selector := c.Categorisations[i].Selector
		if selector == nil || selector.CVEScoreRange == nil {
			continue
		}
		if score >= selector.CVEScoreRange.Min && score <= selector.CVEScoreRange.Max {
			return &c.Categorisations[i], true
		}
	}
	return nil, false
}

// CategoriseLicense returns the first categorisation with a licence name selector that
// matches name.
func (c *FindingConfig) CategoriseLicense(name string) (*Categorisation, bool) {
	for i := range c.Categorisations {
		selector := c.Categorisations[i].Selector
		if selector == nil || len(selector.LicenseNames) == 0 {
			continue
		}
		patterns := selector.licenseNames
		if patterns == nil {
			// Not validated: an invalid pattern matches nothing.
			patterns, _ = compilePatterns(selector.LicenseNames)
		}
		for _, pattern := range patterns {
			if pattern.MatchString(name) {
				return &c.Categorisations[i], true
			}
		}
	}
	return nil, false
}

// Categorise returns the categorisation of a finding of the configuration's type as its
// source reported it, given the data of the finding:
//
//   - A vulnerability is categorised by its CVSS score ("cvss_score"). One without a score
//     is categorised by the severity its scanner reports ("severity"): it gets the
//     categorisation of that id, whatever the letter case.
//   - A licence that carries a "severity" gets the categorisation of that id. Any other
//     licence is categorised by its name ("license.name").
//   - A finding of any other type gets the categorisation whose id is its "severity".
//
// It reports false for a finding that fits no categorisation. Such a finding is a fact
// that is recorded, and nothing that is reported.
//
// The "severity" member is therefore part of the finding and has to stay in its data
// wherever the data is stored: for every finding that is not a vulnerability, and for a
// vulnerability without score. Without it such a finding cannot be categorised again,
// neither when it is assessed in another usage nor under another policy. Only for a
// vulnerability with a score is a "severity" beside it of no effect.
func (c *FindingConfig) Categorise(data map[string]any) (*Categorisation, bool) {
	severity, _ := data[memberSeverity].(string)
	switch c.Type {
	case scan.FindingTypeVulnerability:
		if score, ok := toNumber(data[memberCVSSScore]); ok {
			return c.CategoriseScore(score)
		}
		if severity != "" {
			return c.categorisationBySeverity(severity)
		}
		return nil, false
	case FindingTypeLicense:
		if severity != "" {
			return c.CategorisationByID(severity)
		}
		if name := licenseName(data); name != "" {
			return c.CategoriseLicense(name)
		}
		return nil, false
	default:
		if severity != "" {
			return c.CategorisationByID(severity)
		}
		return nil, false
	}
}

// isCategorisable reports whether a finding of the given type carries what any
// configuration needs to categorise it. See FindingConfig.Categorise.
func isCategorisable(t scan.FindingType, data map[string]any) bool {
	if severity, _ := data[memberSeverity].(string); severity != "" {
		return true
	}
	switch t {
	case scan.FindingTypeVulnerability:
		_, scored := toNumber(data[memberCVSSScore])
		return scored
	case FindingTypeLicense:
		return licenseName(data) != ""
	default:
		return false
	}
}

// Matches reports whether findings of the configuration's type are assessed for the
// resource: at least one include filter matches it, or there is none, and no exclude
// filter matches it.
func (c *FindingConfig) Matches(res scan.Resource) bool {
	if len(c.Filter) == 0 {
		return true
	}
	// The normalised extra identity is only needed, and only built, for filters that
	// name one.
	var extraID lazyExtraID
	hasInclude, included := false, false
	for i := range c.Filter {
		filter := &c.Filter[i]
		switch filter.Semantics {
		case FilterInclude:
			hasInclude = true
			if !included && filter.matches(&res, &extraID) {
				included = true
			}
		case FilterExclude:
			if filter.matches(&res, &extraID) {
				return false
			}
		}
	}
	return !hasInclude || included
}

// Load reads finding configurations from a YAML or JSON document in the format of
// odg-core's findings configuration: a list with one entry per finding type. The result
// is validated and ready for use. An empty document gives no configurations.
//
// Differing from odg-core, a reference to a shared configuration is an error matching
// ErrSharedConfigReference, and regular expressions are in Go's syntax.
func Load(r io.Reader) ([]FindingConfig, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read finding configs: %w", err)
	}
	return parseConfigs(data)
}

// parseConfigs decodes and validates a YAML or JSON list of finding configurations.
func parseConfigs(data []byte) ([]FindingConfig, error) {
	document, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse finding configs: %w", err)
	}
	var cfgs []FindingConfig
	if err := json.Unmarshal(document, &cfgs); err != nil {
		return nil, fmt.Errorf("failed to decode finding configs: %w", err)
	}
	if err := validateConfigs(cfgs); err != nil {
		return nil, err
	}
	return cfgs, nil
}

// validateConfigs validates every configuration and that there is one per finding type.
func validateConfigs(cfgs []FindingConfig) error {
	var errs []error
	types := make(map[scan.FindingType]struct{}, len(cfgs))
	for i := range cfgs {
		if err := cfgs[i].Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, ok := types[cfgs[i].Type]; ok {
			errs = append(errs, fmt.Errorf("more than one finding config of type %q", cfgs[i].Type))
		}
		types[cfgs[i].Type] = struct{}{}
	}
	return errors.Join(errs...)
}

// DefaultConfig returns the built-in finding configurations: the vulnerability
// categorisations and the rescoring rule set odg-core ships as its defaults, and the
// categorisations of the findings external tools report as SARIF logs
// ("finding/sarif"). Every call returns a copy of its own.
func DefaultConfig() []FindingConfig {
	cfgs, err := parseConfigs(defaultsYAML)
	if err != nil {
		// The document is part of the binary; a test reads it.
		panic(fmt.Sprintf("triage: invalid built-in defaults: %v", err))
	}
	return cfgs
}

// MarshalFeatures writes finding configurations the way odg-core's /features route
// does. The only difference to the JSON form of a FindingConfig is the allowed
// processing time, which is a number of seconds here, as the user interface computes
// with it. The result is for clients of that route. It is not a configuration: Load,
// where a number without unit counts days, rejects it as soon as a processing time is
// a day or longer.
func MarshalFeatures(cfgs []FindingConfig) ([]byte, error) {
	if cfgs == nil {
		cfgs = []FindingConfig{}
	}
	return json.Marshal(cfgs, runtime.JSONOptions, json.WithMarshalers(json.MarshalToFunc(marshalAPTAsSeconds)))
}

// compilePatterns compiles regular expressions that have to match a whole value,
// ignoring letter case.
func compilePatterns(patterns []string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile("(?i)^(?:" + pattern + ")$")
		if err != nil {
			return nil, fmt.Errorf("invalid regular expression %q: %w", pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

// unmarshalOneOrMany reads a JSON string as a list of one, a list of strings, or null.
func unmarshalOneOrMany[T ~string](dec *jsontext.Decoder) ([]T, error) {
	switch dec.PeekKind() {
	case '"':
		var one T
		if err := json.UnmarshalDecode(dec, &one); err != nil {
			return nil, err
		}
		return []T{one}, nil
	default:
		var many []T
		if err := json.UnmarshalDecode(dec, &many); err != nil {
			return nil, err
		}
		return many, nil
	}
}
