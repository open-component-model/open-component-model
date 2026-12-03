package sarif

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// DefaultFindingType is the type the results of a SARIF log become findings of when the
// caller names none. Its data is described at Report.
const DefaultFindingType scan.FindingType = "finding/sarif"

// AssessmentSuppressed is the status of the source assessment a finding gets from a
// result that is suppressed in its log: the literal a triage policy gives a meaning.
const AssessmentSuppressed = "suppressed"

// Keys of the details of a report made from a SARIF log.
const (
	// DetailTools names the tools of the log, "name version" separated by ", ".
	DetailTools = "sarif_tools"
	// DetailNotFindings counts the results that are no findings: those that say that
	// a rule passed or does not apply. The key is absent when there are none.
	DetailNotFindings = "sarif_results_not_findings"
)

// ReportOptions say how the results of a SARIF log become findings.
type ReportOptions struct {
	// FindingType is the type of the findings, DefaultFindingType when empty. It must
	// be a type whose findings are identified by the member "key" of their data, and
	// cannot be scan.FindingTypeVulnerability.
	FindingType scan.FindingType
}

// Report turns the results of a SARIF log into a scan report, so that what a tool found
// can be recorded like the report of a scanner: under the name of a scanner the caller
// chooses, for an artifact the caller names.
//
// Every result is one finding, except those that say that a rule passed (KindPass) or
// does not apply (KindNotApplicable). The data of a finding is
//
//	{key, rule_id, level, message, locations, tool, properties, severity}
//
// where
//
//   - key identifies the finding among those of the log: the partial fingerprints of the
//     result when it has any ("name=value" in the order of the names, joined by ";"),
//     else its fingerprints in the same form, else the id of its rule with its first
//     location ("uri:line", or the name of a logical location), else with its message.
//     Results with the same key are one finding.
//   - rule_id is the id of the rule and level the level of the result: its own, else
//     the default of its rule, else "warning"; "none" for a result that is no failure.
//   - message is the text of the result, else the short description of its rule.
//   - locations lists the locations as {uri, start_line, end_line, logical}, leaving
//     out what a location does not say.
//   - tool is {name, version} of the tool of the run.
//   - properties are the properties of the result.
//   - severity is a literal a triage policy can categorise by: from the security
//     severity of the result or its rule (SecuritySeverity) CRITICAL from 9.0, HIGH from
//     7.0, MEDIUM from 4.0 and LOW above 0; without one from the level, HIGH for error,
//     MEDIUM for warning, LOW for note and NONE for none.
//
// A result with a suppression that is in force carries it as the assessment of its
// source, with the status AssessmentSuppressed and the justification as comment.
//
// The report is for a target of kind file and has one result that holds every finding;
// its times are those of the first invocation that gives any.
func Report(log *Log, o ReportOptions) (*scan.Report, error) {
	if log == nil {
		return nil, errors.New("no SARIF log")
	}
	findingType := o.FindingType
	switch findingType {
	case "":
		findingType = DefaultFindingType
	case scan.FindingTypeVulnerability:
		return nil, fmt.Errorf("the results of a SARIF log cannot become findings of type %q", findingType)
	}

	report := &scan.Report{Target: scan.TargetKindFile, Results: make([]scan.PlatformResult, 1), Details: map[string]string{}}
	var (
		tools       []string
		notFindings int
		seen        = map[string]struct{}{}
	)
	for ri := range log.Runs {
		run := &log.Runs[ri]
		driver := &run.Tool.Driver
		tools = append(tools, strings.TrimSpace(driver.Name+" "+driver.Version))
		for _, invocation := range run.Invocations {
			if report.StartedAt.IsZero() {
				report.StartedAt = instant(invocation.StartTimeUTC)
			}
			if report.FinishedAt.IsZero() {
				report.FinishedAt = instant(invocation.EndTimeUTC)
			}
		}
		for i := range run.Results {
			result := &run.Results[i]
			if result.Kind == KindPass || result.Kind == KindNotApplicable {
				notFindings++
				continue
			}
			finding, key, err := findingOf(findingType, driver, result)
			if err != nil {
				return nil, fmt.Errorf("runs[%d].results[%d]: %w", ri, i, err)
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			report.Results[0].Other = append(report.Results[0].Other, finding)
		}
	}
	if len(log.Runs) == 1 {
		report.ScannerVersion = log.Runs[0].Tool.Driver.Version
	}
	if len(tools) > 0 {
		report.Details[DetailTools] = strings.Join(tools, ", ")
	}
	if notFindings > 0 {
		report.Details[DetailNotFindings] = strconv.Itoa(notFindings)
	}
	return report, nil
}

// findingOf returns the finding a result is, and its key.
func findingOf(findingType scan.FindingType, driver *ToolComponent, result *Result) (scan.Finding, string, error) {
	rule := ruleOf(driver, result)
	ruleID := result.RuleID
	if ruleID == "" && rule != nil {
		ruleID = rule.ID
	}
	level := levelOf(result, rule)
	message := result.Message.Text
	if message == "" && rule != nil && rule.ShortDescription != nil {
		message = rule.ShortDescription.Text
	}
	locations := make([]any, 0, len(result.Locations))
	for i := range result.Locations {
		if location := locationData(&result.Locations[i]); len(location) > 0 {
			locations = append(locations, location)
		}
	}
	key := keyOf(result, ruleID, message)
	if key == "" {
		return scan.Finding{}, "", errors.New("the result has neither a fingerprint nor a rule nor a location nor a message: nothing identifies it")
	}
	tool := map[string]any{"name": driver.Name}
	if driver.Version != "" {
		tool["version"] = driver.Version
	}
	properties := result.Properties
	if properties == nil {
		properties = map[string]any{}
	}

	data, err := json.Marshal(map[string]any{
		"key":        key,
		"rule_id":    ruleID,
		"level":      level,
		"message":    message,
		"locations":  locations,
		"tool":       tool,
		"properties": properties,
		"severity":   severityOf(result, rule, level),
	}, runtime.JSONOptions)
	if err != nil {
		return scan.Finding{}, "", fmt.Errorf("failed to encode the finding: %w", err)
	}
	finding := scan.Finding{Type: findingType, Data: data}

	var justifications []string
	var inForce []Suppression
	for _, suppression := range result.Suppressions {
		if suppression.Status != "" && suppression.Status != SuppressionAccepted {
			continue
		}
		inForce = append(inForce, suppression)
		if suppression.Justification != "" && !slices.Contains(justifications, suppression.Justification) {
			justifications = append(justifications, suppression.Justification)
		}
	}
	if len(inForce) > 0 {
		raw, err := json.Marshal(map[string]any{"suppressions": inForce}, runtime.JSONOptions)
		if err != nil {
			return scan.Finding{}, "", fmt.Errorf("failed to encode the suppressions: %w", err)
		}
		finding.Assessment = &scan.SourceAssessment{
			Status:  AssessmentSuppressed,
			Comment: strings.Join(justifications, "; "),
			Raw:     jsontext.Value(raw),
		}
	}
	return finding, key, nil
}

// ruleOf returns the rule a result is about, nil when the tool does not describe it.
func ruleOf(driver *ToolComponent, result *Result) *Rule {
	if result.RuleIndex != nil {
		if index := *result.RuleIndex; index >= 0 && index < len(driver.Rules) {
			if rule := &driver.Rules[index]; result.RuleID == "" || result.RuleID == rule.ID {
				return rule
			}
		}
	}
	if result.RuleID == "" {
		return nil
	}
	for i := range driver.Rules {
		if driver.Rules[i].ID == result.RuleID {
			return &driver.Rules[i]
		}
	}
	return nil
}

// levelOf returns the level of a result: none for what is no failure, else its own, the
// default of its rule, or warning.
func levelOf(result *Result, rule *Rule) string {
	if result.Kind != "" && result.Kind != KindFail {
		return LevelNone
	}
	if result.Level != "" {
		return result.Level
	}
	if rule != nil && rule.DefaultConfiguration != nil && rule.DefaultConfiguration.Level != "" {
		return rule.DefaultConfiguration.Level
	}
	return LevelWarning
}

// severityOf returns the severity literal of a result.
func severityOf(result *Result, rule *Rule, level string) string {
	score, ok := securitySeverity(result.Properties)
	if !ok && rule != nil {
		score, ok = securitySeverity(rule.Properties)
	}
	if ok {
		switch {
		case score >= 9:
			return "CRITICAL"
		case score >= 7:
			return "HIGH"
		case score >= 4:
			return "MEDIUM"
		default:
			return "LOW"
		}
	}
	switch level {
	case LevelError:
		return "HIGH"
	case LevelWarning:
		return "MEDIUM"
	case LevelNote:
		return "LOW"
	default:
		return "NONE"
	}
}

// securitySeverity reads the security severity of a property bag. It reports false for
// none, and for a value outside of what counts as one: above 0 up to 10.
func securitySeverity(properties map[string]any) (float64, bool) {
	var score float64
	switch value := properties[SecuritySeverity].(type) {
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return 0, false
		}
		score = parsed
	case float64:
		score = value
	default:
		return 0, false
	}
	return score, score > 0 && score <= 10
}

// keyOf returns what identifies a result among those of its log, "" when nothing does.
func keyOf(result *Result, ruleID, message string) string {
	for _, fingerprints := range []map[string]string{result.PartialFingerprints, result.Fingerprints} {
		if len(fingerprints) == 0 {
			continue
		}
		parts := make([]string, 0, len(fingerprints))
		for _, name := range slices.Sorted(maps.Keys(fingerprints)) {
			parts = append(parts, name+"="+fingerprints[name])
		}
		return strings.Join(parts, ";")
	}
	for i := range result.Locations {
		if place := placeOf(&result.Locations[i]); place != "" {
			return ruleID + "|" + place
		}
	}
	if ruleID == "" && message == "" {
		return ""
	}
	return ruleID + "|" + message
}

// placeOf names a location in one string, "" for a location that says nothing.
func placeOf(location *Location) string {
	if physical := location.PhysicalLocation; physical != nil && physical.ArtifactLocation.URI != "" {
		place := physical.ArtifactLocation.URI
		if physical.Region != nil && physical.Region.StartLine > 0 {
			place += ":" + strconv.Itoa(physical.Region.StartLine)
		}
		return place
	}
	for _, logical := range location.LogicalLocations {
		if logical.FullyQualifiedName != "" {
			return logical.FullyQualifiedName
		}
		if logical.Name != "" {
			return logical.Name
		}
	}
	return ""
}

// locationData returns a location as a member of the data of a finding.
func locationData(location *Location) map[string]any {
	data := map[string]any{}
	if physical := location.PhysicalLocation; physical != nil {
		if physical.ArtifactLocation.URI != "" {
			data["uri"] = physical.ArtifactLocation.URI
		}
		if region := physical.Region; region != nil {
			if region.StartLine > 0 {
				data["start_line"] = region.StartLine
			}
			if region.EndLine > 0 {
				data["end_line"] = region.EndLine
			}
		}
	}
	for _, logical := range location.LogicalLocations {
		if name := cmp.Or(logical.FullyQualifiedName, logical.Name); name != "" {
			data["logical"] = name
			break
		}
	}
	return data
}

// instant reads an RFC 3339 instant. Zero for what is none.
func instant(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
