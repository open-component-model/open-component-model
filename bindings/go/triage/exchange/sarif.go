package exchange

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

const (
	// FingerprintName is the name of the partial fingerprint that identifies a finding
	// of a usage across scans: the SHA-256 of the lineage of the usage
	// (scan.Resource.LineageKey), the type of the finding and its key.
	FingerprintName = "odgFinding/v1"
	// fingerprintLineHash is the name of the one partial fingerprint GitHub code
	// scanning reads. It is given the same value, so that findings are told apart
	// there although they have no line of source to hash.
	fingerprintLineHash = "primaryLocationLineHash"
	// unknownScanner names the tool of findings whose scanner is not known.
	unknownScanner = "unknown"
	// descriptionLimit is the number of characters code scanning services show of the
	// description of a rule.
	descriptionLimit = 1024
)

// The kinds of logical location a result names.
const (
	logicalResource = "resource"
	logicalPackage  = "module"
)

// SARIF returns a SARIF 2.1.0 log with one run per scanner and one result per finding
// and resource.
//
//   - A run is one scanner in one version. Its rules are what its findings are about:
//     the vulnerability, by its id, with its summary as description, its recommendation
//     and advisories as help and its CVSS score as the property "security-severity",
//     which code scanning services rate a result by; the licence, by its name; for
//     findings of other types the member rule_id of their data, else their type.
//   - The level of a result follows the EFFECTIVE severity, by its value: "error" from
//     4 (HIGH and CRITICAL in the built-in policy), "warning" from 2 (MEDIUM), "note"
//     for 1 (LOW). A finding whose effective value is 0 is no failure: its kind is
//     "informational" and its level "none".
//   - A finding that was decided to need no attention, by a rescoring to a value of 0 or
//     by an external assessment that was applied, carries a suppression of kind
//     "external" and status "accepted" whose justification is the comment of the
//     rescoring, followed by its VEX justification in brackets, or what the source said.
//     A rescoring to another severity is no suppression: it shows in the level.
//   - The location of a result has no file. Its artifact is the usage as a relative
//     path, "<component>/<resource>", which stays the same across versions and which
//     code scanning services accept (they refuse or cannot show other URIs); the package
//     URL of the artifact (vex.ProductID) is the description of the artifact location
//     and the property PropertyArtifact. The region is line 1, which those services
//     ask for. The logical locations name the usage (kind "resource") and the package
//     (kind "module").
//   - The partial fingerprints identify the finding across scans (FingerprintName, and
//     the same value under the name GitHub reads).
//   - The properties of a result say which usage it is about and carry the values SARIF
//     has no member for (the names start with PropertyPrefix); the triage policy is a
//     property of the run.
//   - A resource that was skipped or failed is a notification of the runs of its
//     scanners (level "note" or "error", with the reason); a run with a failed resource
//     says that its execution was not successful.
//
// Results are ordered by resource, rule and finding; rules by id; runs by scanner. It is
// an error when a finding has no key: nothing would tell it from another one.
func SARIF(results []Result, o Options) (*sarif.Log, error) {
	type runKey struct{ name, version string }
	builders := map[runKey]*runBuilder{}
	builderOf := func(scanner Scanner) *runBuilder {
		key := runKey{cmp.Or(scanner.Name, unknownScanner), scanner.Version}
		builder, ok := builders[key]
		if !ok {
			builder = &runBuilder{name: key.name, version: key.version, rules: map[string]sarif.Rule{}, successful: true}
			builders[key] = builder
		}
		return builder
	}

	for ri := range results {
		result := &results[ri]
		if !result.Succeeded() {
			notification := sarif.Notification{
				Level:     sarif.LevelNote,
				Message:   sarif.Message{Text: fmt.Sprintf("%s was %s: %s", usageName(result.Resource), result.Status, result.Reason)},
				Locations: []sarif.Location{{LogicalLocations: []sarif.LogicalLocation{resourceLocation(result.Resource)}}},
			}
			if result.Status == StatusFailed {
				notification.Level = sarif.LevelError
				notification.Message.Text = fmt.Sprintf("%s failed to scan: %s", usageName(result.Resource), result.Reason)
			}
			scanners := result.Scanners
			if len(scanners) == 0 {
				scanners = []Scanner{{}}
			}
			for _, scanner := range scanners {
				builder := builderOf(scanner)
				builder.notifications = append(builder.notifications, notification)
				builder.successful = builder.successful && result.Status != StatusFailed
			}
			continue
		}
		for _, scanner := range result.Scanners {
			// A scanner that found nothing has a run that says so.
			builderOf(scanner)
		}
		findings := make([]*Finding, len(result.Findings))
		for fi := range result.Findings {
			findings[fi] = &result.Findings[fi]
		}
		slices.SortStableFunc(findings, func(a, b *Finding) int {
			return cmp.Or(cmp.Compare(ruleID(a), ruleID(b)), cmp.Compare(a.Observation.Type, b.Observation.Type), cmp.Compare(a.Observation.Key, b.Observation.Key))
		})
		for _, finding := range findings {
			if finding.Observation.Key == "" {
				return nil, fmt.Errorf("%s: a finding of type %s has no key", usageName(result.Resource), finding.Observation.Type)
			}
			scanner := result.scannerOf(finding)
			builder := builderOf(scanner)
			id := ruleID(finding)
			if _, ok := builder.rules[id]; !ok {
				builder.rules[id] = ruleOf(finding, id)
			}
			builder.results = append(builder.results, resultOf(result, finding, scanner, id))
		}
	}

	log := &sarif.Log{Schema: sarif.SchemaURI, Version: sarif.Version, Runs: make([]sarif.Run, 0, len(builders))}
	keys := make([]runKey, 0, len(builders))
	for key := range builders {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b runKey) int { return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.version, b.version)) })
	for _, key := range keys {
		log.Runs = append(log.Runs, builders[key].run(o))
	}
	return log, nil
}

// runBuilder collects what becomes one run.
type runBuilder struct {
	name, version string
	rules         map[string]sarif.Rule
	results       []sarif.Result
	notifications []sarif.Notification
	successful    bool
}

// run returns the run: its rules ordered by id, and its results pointing at them.
func (b *runBuilder) run(o Options) sarif.Run {
	ids := make([]string, 0, len(b.rules))
	for id := range b.rules {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	run := sarif.Run{
		Tool:        sarif.Tool{Driver: sarif.ToolComponent{Name: b.name, Version: b.version, Rules: make([]sarif.Rule, len(ids))}},
		Invocations: []sarif.Invocation{{ExecutionSuccessful: b.successful, ToolExecutionNotifications: b.notifications}},
		Results:     b.results,
	}
	index := make(map[string]int, len(ids))
	for i, id := range ids {
		run.Tool.Driver.Rules[i] = b.rules[id]
		index[id] = i
	}
	for i := range run.Results {
		run.Results[i].RuleIndex = new(index[run.Results[i].RuleID])
	}
	if run.Results == nil {
		run.Results = []sarif.Result{}
	}
	if o.TriagePolicy != "" {
		run.Properties = map[string]any{PropertyTriagePolicy: o.TriagePolicy}
	}
	return run
}

// ruleID returns the id of the rule a finding is a result of.
func ruleID(f *Finding) string {
	data := f.Observation.Data
	switch f.Observation.Type {
	case scan.FindingTypeVulnerability:
		if id := stringMember(data, "cve"); id != "" {
			return id
		}
	case scan.FindingTypeLicense:
		license, _ := data["license"].(map[string]any)
		if name := stringMember(license, "name"); name != "" {
			return name
		}
	default:
		if id := stringMember(data, "rule_id"); id != "" {
			return id
		}
	}
	return string(f.Observation.Type)
}

// ruleOf returns the rule of a finding.
func ruleOf(f *Finding, id string) sarif.Rule {
	data := f.Observation.Data
	rule := sarif.Rule{ID: id, ShortDescription: &sarif.Message{Text: id}}
	switch f.Observation.Type {
	case scan.FindingTypeVulnerability:
		rule.Properties = map[string]any{"tags": []string{"security", "vulnerability"}}
		// A score of 0 is no security severity to the services that read one.
		if score, ok := numberMember(data, "cvss_score"); ok && score > 0 {
			rule.Properties[sarif.SecuritySeverity] = strconv.FormatFloat(score, 'f', 1, 64)
		}
		summary := stringMember(data, "summary")
		if summary != "" {
			line, _, _ := strings.Cut(summary, "\n")
			rule.ShortDescription.Text = limit(id+": "+strings.TrimSpace(line), descriptionLimit)
			rule.FullDescription = &sarif.Message{Text: limit(summary, descriptionLimit)}
		}
		urls := stringsMember(data, "urls")
		if len(urls) > 0 {
			rule.HelpURI = urls[0]
			for _, advisory := range urls {
				if strings.HasPrefix(advisory, "https://nvd.nist.gov/") {
					rule.HelpURI = advisory
					break
				}
			}
		}
		var help []string
		for _, text := range []string{summary, stringMember(data, "recommendation")} {
			if text != "" {
				help = append(help, text)
			}
		}
		help = append(help, urls...)
		if len(help) > 0 {
			rule.Help = &sarif.Message{Text: strings.Join(help, "\n")}
		}
	case scan.FindingTypeLicense:
		rule.ShortDescription.Text = "Licence " + id
		rule.Properties = map[string]any{"tags": []string{"license"}}
	default:
		if message := stringMember(data, "message"); message != "" {
			rule.ShortDescription.Text = limit(message, descriptionLimit)
		}
	}
	return rule
}

// limit cuts a text to at most n characters, the last of which says that it was cut.
func limit(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	runes := []rune(text)
	return string(runes[:n-1]) + "…"
}

// resourceLocation names a usage as a logical location.
func resourceLocation(r scan.Resource) sarif.LogicalLocation {
	return sarif.LogicalLocation{Name: r.Name, FullyQualifiedName: usageName(r), Kind: logicalResource}
}

// resultOf returns the result of a finding of a resource.
func resultOf(r *Result, f *Finding, scanner Scanner, rule string) sarif.Result {
	data := f.Observation.Data
	assessment := &f.Assessment
	artifact := vex.ProductID(r.Resource)
	hash := fingerprint(r.Resource, f)

	result := sarif.Result{
		RuleID: rule,
		Locations: []sarif.Location{{
			PhysicalLocation: &sarif.PhysicalLocation{
				ArtifactLocation: sarif.ArtifactLocation{URI: usagePath(r.Resource), Description: &sarif.Message{Text: artifact}},
				Region:           &sarif.Region{StartLine: 1},
			},
			LogicalLocations: []sarif.LogicalLocation{resourceLocation(r.Resource)},
		}},
		PartialFingerprints: map[string]string{FingerprintName: hash, fingerprintLineHash: hash},
	}
	result.Kind, result.Level = kindAndLevel(assessment.EffectiveValue)

	subject := rule
	if name := stringMember(data, "package_name"); name != "" {
		version := stringMember(data, "package_version")
		qualified := cmp.Or(stringMember(data, "purl"), strings.TrimSuffix(name+"@"+version, "@"))
		result.Locations[0].LogicalLocations = append(result.Locations[0].LogicalLocations,
			sarif.LogicalLocation{Name: name, FullyQualifiedName: qualified, Kind: logicalPackage})
		subject = strings.TrimSpace(name+" "+version) + ": " + rule
	} else if message := stringMember(data, "message"); message != "" {
		subject = rule + ": " + message
	}
	result.Message.Text = fmt.Sprintf("%s in %s (severity %s, effective %s)", subject, usageName(r.Resource), assessment.Severity, assessment.EffectiveSeverity)

	if assessment.EffectiveValue == 0 {
		if decided := stateOf(f); decided.status == vex.StatusNotAffected || decided.status == vex.StatusFixed {
			justification := decided.detail
			if decided.justification != "" {
				justification = strings.TrimSpace(justification + " [" + string(decided.justification) + "]")
			}
			result.Suppressions = []sarif.Suppression{{
				Kind: sarif.SuppressionExternal, Status: sarif.SuppressionAccepted, Justification: justification,
			}}
		}
	}

	properties := map[string]any{PropertyArtifact: artifact}
	for _, p := range resourceProperties(r) {
		properties[p.name] = p.value
	}
	for _, p := range findingProperties(r, f) {
		properties[p.name] = p.value
	}
	if !scanner.DBUpdatedAt.IsZero() {
		properties[PropertyDBUpdatedAt] = scanner.DBUpdatedAt.UTC().Format(time.RFC3339)
	}
	result.Properties = properties
	return result
}

// kindAndLevel returns the kind and the level of a result for the effective value of its
// finding. The kind is empty for a failure, which is the kind a result has by default.
func kindAndLevel(effective int) (kind, level string) {
	switch {
	case effective <= 0:
		return sarif.KindInformational, sarif.LevelNone
	case effective == 1:
		return "", sarif.LevelNote
	case effective < 4:
		return "", sarif.LevelWarning
	default:
		return "", sarif.LevelError
	}
}

// SARIFReport turns the results of a SARIF log into a scan report (sarif.Report), for a
// finding type that findings made that way can be recorded under: one whose findings
// are identified by the member "key" of their data (triage.ObservationKey), as
// sarif.DefaultFindingType is. Types with a key of their own, among them
// "finding/sast", are refused: every finding of the log would be one and the same.
func SARIFReport(log *sarif.Log, o sarif.ReportOptions) (*scan.Report, error) {
	findingType := cmp.Or(o.FindingType, sarif.DefaultFindingType)
	const probe = "probe"
	if key, err := triage.ObservationKey(findingType, map[string]any{"key": probe}); err != nil || key != probe {
		return nil, fmt.Errorf("findings of type %q are not identified by the key of their data: the results of a SARIF log cannot become findings of that type; use %q or a type of your own",
			findingType, sarif.DefaultFindingType)
	}
	return sarif.Report(log, o)
}
