package componentversion

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
	"ocm.software/open-component-model/bindings/go/triage"
)

// none is what a table cell without a value shows.
const none = "-"

// writeResults writes the results in the given format.
func writeResults(w io.Writer, format string, scanner scan.Capabilities, policy triage.Policy, results []result) error {
	switch format {
	case render.OutputFormatTable.String():
		return writeResultsTable(w, results)
	case render.OutputFormatJSON.String():
		data, err := json.Marshal(newResultsDocument(scanner, policy, results), runtime.JSONOptions, jsontext.WithIndent("  "))
		if err != nil {
			return fmt.Errorf("encoding the scan results failed: %w", err)
		}
		_, err = w.Write(append(data, '\n'))
		return err
	case render.OutputFormatYAML.String():
		data, err := json.Marshal(newResultsDocument(scanner, policy, results), runtime.JSONOptions)
		if err != nil {
			return fmt.Errorf("encoding the scan results failed: %w", err)
		}
		if data, err = yaml.JSONToYAML(data); err != nil {
			return fmt.Errorf("encoding the scan results failed: %w", err)
		}
		_, err = w.Write(data)
		return err
	default:
		return fmt.Errorf("invalid output format %q", format)
	}
}

// document is the JSON and YAML form of the results of a run.
type document struct {
	// Scanner is the scanner the findings come from.
	Scanner scannerDocument `json:"scanner"`
	// TriagePolicy is the hash of the triage policy the findings were assessed with.
	TriagePolicy string `json:"triage_policy"`
	// Results has one entry per resource, in the order of the component versions and of
	// the resources in their descriptors.
	Results []resultDocument `json:"results"`
}

type scannerDocument struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// DBUpdatedAt is when the vulnerability database of the scanner was built, null for
	// a scanner without one.
	DBUpdatedAt *time.Time `json:"db_updated_at"`
}

// resourceDocument is a resource in the form of the scanner contract, which the API of
// an Open Delivery Gear service uses as well: component_name, component_version, name,
// version, type, extra_identity, digest and, for what is not a resource, kind.
type resourceDocument = servicev1.Resource

type resultDocument struct {
	Resource resourceDocument `json:"resource"`
	// Target is the kind of target the scanner was given.
	Target string `json:"target,omitempty"`
	// Platforms are the platforms that were scanned; empty for content without.
	Platforms []string `json:"platforms"`
	// Status is succeeded, skipped or failed.
	Status string `json:"status"`
	// Reason says why the resource was skipped or failed.
	Reason   string            `json:"reason,omitempty"`
	Findings []findingDocument `json:"findings"`
}

type findingDocument struct {
	Type scan.FindingType `json:"type"`
	// Platforms are the platforms the finding was found on; empty when the scanner
	// attributes findings to none.
	Platforms              []string       `json:"platforms"`
	Data                   map[string]any `json:"data"`
	Severity               string         `json:"severity"`
	SeverityValue          int            `json:"severity_value"`
	EffectiveSeverity      string         `json:"effective_severity"`
	EffectiveSeverityValue int            `json:"effective_severity_value"`
	// DueDate is a date (YYYY-MM-DD), null without deadline.
	DueDate            *string            `json:"due_date"`
	Rescoring          *rescoringDocument `json:"rescoring"`
	ExternalAssessment *externalDocument  `json:"external_assessment"`
}

type rescoringDocument struct {
	Severity string       `json:"severity"`
	Comment  string       `json:"comment"`
	Scope    triage.Scope `json:"scope"`
}

type externalDocument struct {
	Source    string                 `json:"source"`
	Status    string                 `json:"status"`
	Meaning   triage.ExternalMeaning `json:"meaning"`
	Automated bool                   `json:"automated"`
	Applied   bool                   `json:"applied"`
}

func newResultsDocument(scanner scan.Capabilities, policy triage.Policy, results []result) document {
	doc := document{
		Scanner:      scannerDocument{Name: scanner.Name, Version: scanner.Version},
		TriagePolicy: policy.Hash,
		Results:      make([]resultDocument, len(results)),
	}
	if !scanner.DBUpdatedAt.IsZero() {
		doc.Scanner.DBUpdatedAt = new(scanner.DBUpdatedAt.UTC())
	}
	for i := range results {
		res := &results[i]
		entry := resultDocument{
			Resource:  newResourceDocument(res.resource),
			Target:    string(res.target),
			Platforms: emptyIfNil(res.platforms),
			Status:    res.status,
			Reason:    res.reason,
			Findings:  make([]findingDocument, len(res.findings)),
		}
		for j := range res.findings {
			entry.Findings[j] = newFindingDocument(&res.findings[j])
		}
		doc.Results[i] = entry
	}
	return doc
}

func newFindingDocument(f *finding) findingDocument {
	doc := findingDocument{
		Type:                   f.observation.Type,
		Platforms:              emptyIfNil(f.observation.Platforms),
		Data:                   f.observation.Data,
		Severity:               f.assessment.Severity,
		SeverityValue:          f.assessment.SeverityValue,
		EffectiveSeverity:      f.assessment.EffectiveSeverity,
		EffectiveSeverityValue: f.assessment.EffectiveValue,
	}
	if !f.assessment.DueDate.IsZero() {
		doc.DueDate = new(f.assessment.DueDate.Format(time.DateOnly))
	}
	if rescoring := f.assessment.Rescoring; rescoring != nil {
		doc.Rescoring = &rescoringDocument{Severity: rescoring.Severity, Comment: rescoring.Comment, Scope: rescoring.Scope.Scope}
	}
	if external := f.assessment.External; external != nil {
		doc.ExternalAssessment = &externalDocument{
			Source:    external.Source,
			Status:    external.Status,
			Meaning:   external.Meaning,
			Automated: external.Automated,
			Applied:   f.assessment.ExternalApplied,
		}
	}
	return doc
}

func emptyIfNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// tableHeader are the columns of the table output: one row per finding of a resource.
var tableHeader = table.Row{"COMPONENT", "RESOURCE", "VERSION", "PLATFORMS", "PACKAGE", "INSTALLED", "ID", "CVSS", "SEVERITY", "EFFECTIVE", "DUE"}

// tableRow is a row of the table output with what rows are ordered by.
type tableRow struct {
	cells     table.Row
	effective int
	// score is the CVSS score, -1 without one.
	score        float64
	resource, id string
}

// writeResultsTable writes one row per finding, the ones that matter most first: by effective
// severity, then by CVSS score, then by resource and id. Resources that were skipped or
// failed follow with one row each that has the reason where findings have their id.
func writeResultsTable(w io.Writer, results []result) error {
	var findings, others []tableRow
	for i := range results {
		res := &results[i]
		component := res.resource.ComponentName + ":" + res.resource.ComponentVersion
		resource := res.resource.Name
		if extra := scan.NormaliseExtraIdentity(res.resource.ExtraIdentity, false); extra != "" {
			resource += " (" + extra + ")"
		}
		version := cmp.Or(res.resource.Version, none)

		if res.status != statusSucceeded {
			// The reason of a failure can be the error output of a tool: one line of it.
			reason := res.status + ": " + strings.Join(strings.Fields(res.reason), " ")
			others = append(others, tableRow{
				cells: table.Row{component, resource, version, none, none, none, reason, none, none, none, none},
			})
			continue
		}
		for j := range res.findings {
			f := &res.findings[j]
			row := tableRow{effective: f.assessment.EffectiveValue, score: -1, resource: component + "/" + resource, id: findingID(f)}
			score := none
			if value, ok := f.observation.Data["cvss_score"].(float64); ok {
				row.score = value
				score = strconv.FormatFloat(value, 'f', 1, 64)
			}
			due := none
			if !f.assessment.DueDate.IsZero() {
				due = f.assessment.DueDate.Format(time.DateOnly)
			}
			row.cells = table.Row{
				component, resource, version,
				cmp.Or(strings.Join(f.observation.Platforms, ","), none),
				tableCellText(f.observation.Data["package_name"]),
				tableCellText(f.observation.Data["package_version"]),
				row.id, score,
				f.assessment.Severity, f.assessment.EffectiveSeverity, due,
			}
			findings = append(findings, row)
		}
	}
	slices.SortStableFunc(findings, func(a, b tableRow) int {
		return cmp.Or(
			cmp.Compare(b.effective, a.effective),
			cmp.Compare(b.score, a.score),
			cmp.Compare(a.resource, b.resource),
			cmp.Compare(a.id, b.id),
		)
	})

	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.AppendHeader(tableHeader)
	for _, row := range findings {
		t.AppendRow(row.cells)
	}
	for _, row := range others {
		t.AppendRow(row.cells)
	}
	style := table.StyleLight
	style.Options.DrawBorder = false
	t.SetStyle(style)
	t.Render()
	return nil
}

// findingID returns what identifies the issue a finding is about: the id of a
// vulnerability, the name of a licence, for other types whatever triage matches
// rescorings on.
func findingID(f *finding) string {
	subject, err := triage.FindingSubject(f.observation.Type, f.observation.Data)
	if err != nil || len(subject.IDs) == 0 || subject.IDs[0] == "" {
		return f.observation.Key
	}
	return subject.IDs[0]
}

// tableCellText returns a member of the data of a finding as a table cell.
func tableCellText(value any) string {
	if s, ok := value.(string); ok && s != "" {
		return s
	}
	return none
}

// newResourceDocument returns a resource in the form of the scanner contract. The kind
// is left out for a resource, which is what a usage without a kind is.
func newResourceDocument(res scan.Resource) resourceDocument {
	doc := resourceDocument{
		ComponentName:    res.ComponentName,
		ComponentVersion: res.ComponentVersion,
		Name:             res.Name,
		Version:          res.Version,
		Type:             res.Type,
		ExtraIdentity:    res.ExtraIdentity,
		Digest:           res.Digest,
	}
	if res.EffectiveKind() != scan.KindResource {
		doc.Kind = servicev1.ResourceKind(res.Kind)
	}
	return doc
}
