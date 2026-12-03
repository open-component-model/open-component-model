package triage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// Operation is what a rule does to the categorisation of a finding. It is one of two
// things:
//
//   - A reference (Ref): "set-to-<categorisation id>" sets that categorisation. On a rule
//     it may also be the name of an operation of the rule set.
//   - A move (Order, Value): the categorisation moves Value steps along Order and stops
//     at its ends.
//
// In JSON a reference is a string and a move an object {"order": [...], "value": n}.
type Operation struct {
	// Ref is "set-to-<categorisation id>" or the name of an operation of the rule set.
	Ref string
	// Order lists categorisation ids, the most severe first.
	Order []string
	// Value is the number of steps along Order; it may be negative. Default: 1.
	Value int
}

type operationMove struct {
	Order []string `json:"order"`
	Value int      `json:"value"`
}

// MarshalJSONTo writes a reference as a string and a move as an object.
func (o Operation) MarshalJSONTo(enc *jsontext.Encoder) error {
	if o.Ref != "" {
		return enc.WriteToken(jsontext.String(o.Ref))
	}
	return json.MarshalEncode(enc, operationMove{Order: o.Order, Value: o.Value}, runtime.JSONOptions)
}

// UnmarshalJSONFrom reads a string as a reference and an object as a move.
func (o *Operation) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == '"' {
		var ref string
		if err := json.UnmarshalDecode(dec, &ref); err != nil {
			return err
		}
		*o = Operation{Ref: ref}
		return nil
	}
	move := operationMove{Value: 1}
	if err := json.UnmarshalDecode(dec, &move); err != nil {
		return err
	}
	*o = Operation{Order: move.Order, Value: move.Value}
	return nil
}

// CVSSRule is one rule on CVSS metrics inside a Rule.
type CVSSRule struct {
	// CVEValues are the CVSS metric values the rule is for, each as "<metric>:<letter>"
	// with one of the metrics AV, AC, PR, UI, C, I and A. A vulnerability matches when,
	// for every metric named, its value is among the ones listed.
	CVEValues []string `json:"cve_values"`
	// Operation is what the rule does when it matches.
	Operation Operation `json:"operation"`
}

// Rule is an entry of a rule set.
//
// A rule on vulnerabilities names one value of a risk profile (CategoryValue) and holds
// the CVSS rules (Rules) that apply to resources with that value. Rules of other shapes,
// such as odg-core's rules on SAST findings, are kept as they are and take no part in
// RuleSet.Rescore.
type Rule struct {
	// Name names the rule. It is what a rescoring lists as its matching rule.
	Name string `json:"name,omitempty"`
	// CategoryValue is "<risk profile member>:<value>", for example
	// "network_exposure:public".
	CategoryValue string `json:"category_value,omitempty"`
	// Rules are the CVSS rules for resources with CategoryValue.
	Rules []CVSSRule `json:"rules,omitempty"`
	// Operation is the operation of a rule that is not a rule on vulnerabilities.
	Operation *Operation `json:"operation,omitempty"`
	// Other holds the members of rules this package does not interpret.
	Other map[string]any `json:",embed"`
}

// RuleSet is a set of rules that derive the categorisation of a vulnerability from the
// risk profile of the resource it was found in. Its JSON form is the one of a rescoring
// rule set in odg-core's findings configuration.
type RuleSet struct {
	// Name names the rule set.
	Name string `json:"name"`
	// Description says what the rule set is for.
	Description string `json:"description,omitempty"`
	// Operations are operations rules refer to by name.
	Operations map[string]Operation `json:"operations,omitempty"`
	// Rules are applied in order.
	Rules []Rule `json:"rules"`

	// compiled is the rule set prepared for Rescore, set by FindingConfig.Validate.
	compiled []compiledRule
	// ready says that compiled is set, which may be empty.
	ready bool
}

// compiledRule is one CVSS rule with everything resolved.
type compiledRule struct {
	name      string
	attribute profileAttribute
	value     string
	// allowed holds, per CVSS metric, the letters the rule accepts as a bit set; zero for
	// a metric the rule does not name.
	allowed [metricCount]uint32
	// setTo is the categorisation the rule sets; "" when it moves along order.
	setTo string
	order []string
	steps int
}

// compile validates the rule set against the categorisation ids of its finding
// configuration and prepares it for Rescore.
func (rs *RuleSet) compile(categorisations map[string]struct{}) error {
	compiled, err := rs.compileRules(categorisations)
	if err != nil {
		return err
	}
	rs.compiled, rs.ready = compiled, true
	return nil
}

// compileRules resolves and checks every rule. Without categorisations, ids are not checked.
func (rs *RuleSet) compileRules(categorisations map[string]struct{}) ([]compiledRule, error) {
	var errs []error
	known := func(id string) bool {
		if categorisations == nil {
			return true
		}
		_, ok := categorisations[id]
		return ok
	}
	// check validates an operation the way it is going to be applied.
	check := func(op Operation) error {
		if op.Ref != "" {
			if id, ok := strings.CutPrefix(op.Ref, setToPrefix); !ok || !known(id) {
				return fmt.Errorf("no categorisation matches operation %q", op.Ref)
			}
			return nil
		}
		if len(op.Order) == 0 {
			return errors.New("an operation needs an order or has to be of the form " + setToPrefix + "<categorisation id>")
		}
		for _, id := range op.Order {
			if !known(id) {
				return fmt.Errorf("no categorisation matches %q in the order %q", id, op.Order)
			}
		}
		return nil
	}
	// resolve replaces the name of an operation of the rule set by that operation.
	resolve := func(op Operation) Operation {
		if named, ok := rs.Operations[op.Ref]; ok && op.Ref != "" {
			return named
		}
		return op
	}

	for _, name := range slices.Sorted(maps.Keys(rs.Operations)) {
		if err := check(rs.Operations[name]); err != nil {
			errs = append(errs, fmt.Errorf("operation %q: %w", name, err))
		}
	}

	var compiled []compiledRule
	for i := range rs.Rules {
		rule := &rs.Rules[i]
		if rule.CategoryValue == "" {
			if rule.Operation != nil {
				if err := check(resolve(*rule.Operation)); err != nil {
					errs = append(errs, fmt.Errorf("rule %q: %w", rule.Name, err))
				}
			}
			continue
		}
		attribute, value, err := parseCategoryValue(rule.CategoryValue)
		if err != nil {
			errs = append(errs, fmt.Errorf("rule %q: %w", rule.Name, err))
			continue
		}
		for _, cvssRule := range rule.Rules {
			op := resolve(cvssRule.Operation)
			if err := check(op); err != nil {
				errs = append(errs, fmt.Errorf("rule %q: %w", rule.Name, err))
				continue
			}
			allowed, err := parseCVEValues(cvssRule.CVEValues)
			if err != nil {
				errs = append(errs, fmt.Errorf("rule %q: %w", rule.Name, err))
				continue
			}
			compiled = append(compiled, compiledRule{
				name:      rule.Name,
				attribute: attribute,
				value:     value,
				allowed:   allowed,
				setTo:     strings.TrimPrefix(op.Ref, setToPrefix),
				order:     op.Order,
				steps:     op.Value,
			})
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return compiled, nil
}

// parseCategoryValue parses "<risk profile member>:<value>".
func parseCategoryValue(categoryValue string) (profileAttribute, string, error) {
	name, value, _ := strings.Cut(categoryValue, ":")
	for a := range attributeCount {
		if profileAttributes[a].name != name {
			continue
		}
		if a == attributeAuthenticationEnforced {
			// The value is a YAML boolean in odg-core.
			switch strings.ToLower(value) {
			case "true", "yes", "on":
				return a, "true", nil
			case "false", "no", "off":
				return a, "false", nil
			default:
				return 0, "", fmt.Errorf("invalid category_value %q: %q is not a boolean", categoryValue, value)
			}
		}
		value, err := normaliseProfileValue(a, value)
		if err != nil {
			return 0, "", fmt.Errorf("invalid category_value %q: %w", categoryValue, err)
		}
		return a, value, nil
	}
	return 0, "", fmt.Errorf("invalid category_value %q: unknown risk profile member %q", categoryValue, name)
}

// parseCVEValues parses a list of "<metric>:<letter>" into one bit set of letters per
// metric.
func parseCVEValues(cveValues []string) ([metricCount]uint32, error) {
	var allowed [metricCount]uint32
	for _, cveValue := range cveValues {
		name, value, _ := strings.Cut(cveValue, ":")
		known := false
		for m := range metricCount {
			// odg-core has no rules on the scope.
			if cvssMetrics[m].name != name || m == metricS {
				continue
			}
			if len(value) != 1 || strings.IndexByte(cvssMetrics[m].values, value[0]) < 0 {
				return allowed, fmt.Errorf("invalid cve_values entry %q: %q is not a value of %s", cveValue, value, name)
			}
			allowed[m] |= 1 << (value[0] - 'A')
			known = true
		}
		if !known {
			return allowed, fmt.Errorf("invalid cve_values entry %q: unknown CVSS metric %q", cveValue, name)
		}
	}
	return allowed, nil
}

// matches reports whether the rule is for a resource with the given profile and a
// vulnerability with the given metrics.
func (r *compiledRule) matches(p *RiskProfile, v *CVSSv3) bool {
	if attributeOf(p, r.attribute) != r.value {
		return false
	}
	for m := range metricCount {
		if r.allowed[m] == 0 {
			continue
		}
		value := *metricOf(v, m)
		if len(value) != 1 || value[0] < 'A' || value[0] > 'Z' || r.allowed[m]&(1<<(value[0]-'A')) == 0 {
			return false
		}
	}
	return true
}

// apply returns the categorisation the rule turns current into.
func (r *compiledRule) apply(current string) (string, error) {
	if r.setTo != "" {
		return r.setTo, nil
	}
	i := slices.Index(r.order, current)
	if i < 0 {
		return "", fmt.Errorf("rule %q: categorisation %q is not part of the order %q", r.name, current, r.order)
	}
	return r.order[min(max(i+r.steps, 0), len(r.order)-1)], nil
}

// Rescore derives the categorisation of a vulnerability with the CVSS metrics v, found
// in a resource with the risk profile p, from its current categorisation.
//
// Every rule is looked at in order. A rule matches when the profile has the rule's
// category value and the metrics have, for each metric the rule names, one of its
// values. The operations of the matching rules are applied one after the other, each to
// the result of the one before. matched lists the names of the rules that matched, in
// that order; it is empty, and severity is current, when none did.
//
// It is an error when a rule moves along an order the categorisation it is applied to
// is not part of.
func (rs *RuleSet) Rescore(p RiskProfile, v CVSSv3, current string) (severity string, matched []string, err error) {
	rules := rs.compiled
	if !rs.ready {
		// Not validated as part of a finding configuration.
		if rules, err = rs.compileRules(nil); err != nil {
			return "", nil, fmt.Errorf("rescoring ruleset %q: %w", rs.Name, err)
		}
	}
	severity = current
	for i := range rules {
		rule := &rules[i]
		if !rule.matches(&p, &v) {
			continue
		}
		if matched == nil {
			matched = make([]string, 0, min(len(rules), 8))
		}
		matched = append(matched, rule.name)
		if severity, err = rule.apply(severity); err != nil {
			return "", nil, fmt.Errorf("rescoring ruleset %q: %w", rs.Name, err)
		}
	}
	return severity, matched, nil
}
