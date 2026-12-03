package service

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
)

// Exchange writes what is stored as documents of standard formats and reads such
// documents. How a finding and its assessment look in a format, and what a document of
// a format means for triage, is decided by the libraries (triage/exchange, triage/vex,
// scan/sarif): this service selects, reads and stores, and maps nothing itself.
type Exchange struct{ *core }

// ExportFormat is a format findings and their triage are exported in.
type ExportFormat string

// The formats of an export.
const (
	// ExportCycloneDX is a CycloneDX 1.6 BOM with vulnerabilities and their analysis.
	ExportCycloneDX ExportFormat = "cyclonedx"
	// ExportOpenVEX is an OpenVEX 0.2.0 document.
	ExportOpenVEX ExportFormat = "openvex"
	// ExportSARIF is a SARIF 2.1.0 log.
	ExportSARIF ExportFormat = "sarif"
)

// The media types of the formats.
const (
	MediaTypeCycloneDX = "application/vnd.cyclonedx+json"
	MediaTypeOpenVEX   = "application/vex+json"
	MediaTypeSARIF     = "application/sarif+json"
)

// MaxExportFindings is how many findings one export holds. The libraries build a
// document as a whole and encode it as a whole before they write it, so an export is
// held in memory: this is what bounds it. A policy with more is exported resource by
// resource.
//
// Measured for vulnerability findings with the texts a scanner reports
// (TestExportHoldsItsFindingsOnce): the input holds about 2.3 kB per finding; the
// document beside it 1.2 kB (CycloneDX) to 2.0 kB (SARIF); the encoded text 1.1 kB
// (OpenVEX), 2.2 kB (CycloneDX) and 3.8 kB (SARIF). The input is released before the
// document is encoded, so the peak is the larger of input plus document and document
// plus text (plus what the encoder's buffer has to spare while it grows): for the limit
// about 220 MB while a SARIF log is built and up to 300 to 500 MB while it is encoded.
const MaxExportFindings = 50000

// ExportInput says what to export.
type ExportInput struct {
	// PolicyID is the scan policy whose resources are exported.
	PolicyID string
	// ResourceID narrows the export to one resource the policy selects; nil is all.
	ResourceID *int64
	Format     ExportFormat
}

// Export is a document that is ready to be written.
type Export struct {
	// MediaType is the media type of the document.
	MediaType string
	// Filename names the document as a file.
	Filename string
	// Resources and Findings count what the document was made from.
	Resources int
	Findings  int
	// Omitted counts the findings among them the format has no place for.
	Omitted int

	write func(io.Writer) error
}

// Write writes the document. It is encoded as a whole and then written with one call.
func (e *Export) Write(w io.Writer) error {
	return e.write(w)
}

// Export returns the open findings of the resources a scan policy selects at present,
// each with its assessment in that resource, as a document of the format.
//
// An export is of one policy, and so of the usages of one tenant: an assessment belongs
// to a usage, and a document about usages of several policies or tenants would say
// different things about the same artifact. The policy must be one the principal reads
// and not be deleted, and the resource one the policy selects (ErrNotFound otherwise).
//
// Everything is read in one snapshot of the database, so the document says what was
// stored at one instant. The findings are read page by page and kept once, as the input
// of the library that writes the format; what the store answered is dropped page by
// page. The input is released when the document is built, before it is encoded. A
// policy with more than MaxExportFindings findings is refused.
func (s Exchange) Export(ctx context.Context, p auth.Principal, in ExportInput) (*Export, error) {
	scope, err := scopeOf(p, readers)
	if err != nil {
		return nil, err
	}
	export := &Export{}
	var extension string
	switch in.Format {
	case ExportCycloneDX:
		export.MediaType, extension = MediaTypeCycloneDX, "cdx.json"
	case ExportOpenVEX:
		export.MediaType, extension = MediaTypeOpenVEX, "openvex.json"
	case ExportSARIF:
		export.MediaType, extension = MediaTypeSARIF, "sarif"
	default:
		return nil, invalidf("format %q is not one of cyclonedx, openvex and sarif", in.Format)
	}
	if !ValidPolicyID(in.PolicyID) {
		return nil, invalidf("%q is not the id of a scan policy", in.PolicyID)
	}
	policy, err := s.policyVisible(ctx, in.PolicyID, scope)
	if err != nil {
		return nil, err
	}
	if policy == nil || policy.DeletedAt != nil {
		return nil, notFoundf("scan policy %q does not exist", in.PolicyID)
	}
	triagePolicy, err := s.policy(ctx)
	if err != nil {
		return nil, err
	}
	results, err := s.exportResults(ctx, policy, in.ResourceID, triagePolicy)
	if err != nil {
		return nil, err
	}
	export.Filename = policy.ID
	if in.ResourceID != nil {
		export.Filename += "." + strconv.FormatInt(*in.ResourceID, 10)
	}
	export.Filename += "." + extension
	export.Resources = len(results)
	for i := range results {
		export.Findings += len(results[i].Findings)
	}

	options := exchange.Options{TriagePolicy: triagePolicy.Hash, Timestamp: time.Now().UTC().Truncate(time.Second)}
	options.ComponentName, options.ComponentVersion = exportSubject(policy, results)
	switch in.Format {
	case ExportCycloneDX:
		document, omitted, err := exchange.CycloneDX(results, options)
		if err != nil {
			return nil, fmt.Errorf("exporting scan policy %q as CycloneDX: %w", policy.ID, err)
		}
		export.Omitted, export.write = omitted, document.Write
	case ExportOpenVEX:
		document, omitted, err := exchange.OpenVEX(results, options)
		if err != nil {
			return nil, fmt.Errorf("exporting scan policy %q as OpenVEX: %w", policy.ID, err)
		}
		export.Omitted, export.write = omitted, document.Write
	case ExportSARIF:
		document, err := exchange.SARIF(results, options)
		if err != nil {
			return nil, fmt.Errorf("exporting scan policy %q as SARIF: %w", policy.ID, err)
		}
		export.write = document.Write
	}
	return export, nil
}

// exportSubject returns the component version a document about the results names as
// what it is about: the component of the policy, with its version when the policy
// selects resources of one version of it only.
func exportSubject(policy *store.Policy, results []exchange.Result) (component, version string) {
	var spec struct {
		Component string `json:"component"`
	}
	if err := json.Unmarshal(policy.Spec, &spec); err == nil {
		component = spec.Component
	}
	if component == "" {
		// A document needs a name for what it is about.
		component = policy.ID
	}
	versions := map[string]struct{}{}
	for i := range results {
		if results[i].Resource.ComponentName == component {
			versions[results[i].Resource.ComponentVersion] = struct{}{}
		}
	}
	if len(versions) == 1 {
		for only := range versions {
			version = only
		}
	}
	return component, version
}

// exportResults reads the resources the policy selects, or the one named, and their
// open findings with their assessments, as the input of the libraries that write the
// formats: one result per resource, in the order of the resource ids.
func (c *core) exportResults(ctx context.Context, policy *store.Policy, resourceID *int64, triagePolicy triage.Policy) ([]exchange.Result, error) {
	visible := store.OnlyTenants(policy.Tenant)
	var results []exchange.Result
	err := c.store.Snapshot(ctx, func(tx *store.Tx) error {
		var reports []store.PolicyResource
		if resourceID != nil {
			report, err := tx.GetPolicyResource(ctx, policy.ID, *resourceID, visible)
			if errors.Is(err, store.ErrNotFound) {
				return notFoundf("scan policy %q does not select resource %d", policy.ID, *resourceID)
			}
			if err != nil {
				return err
			}
			reports = []store.PolicyResource{*report}
		} else {
			page := store.Page{Size: store.MaxPageSize}
			for {
				listed, next, err := tx.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: visible, PolicyID: policy.ID}, page)
				if err != nil {
					return err
				}
				reports = append(reports, listed...)
				if next == "" {
					break
				}
				page.Token = next
			}
		}
		results = make([]exchange.Result, len(reports))
		at := make(map[int64]int, len(reports))
		for i := range reports {
			results[i].Resource = reports[i].Resource.Resource
			at[reports[i].ID] = i
		}

		filter := store.AssessmentFilter{Visible: visible, PolicyID: policy.ID}
		if resourceID != nil {
			filter = store.AssessmentFilter{Visible: visible, ResourceIDs: []int64{*resourceID}}
		}
		rescorings := map[string]*triage.Rescoring{}
		findings := 0
		page := store.Page{Size: store.MaxPageSize}
		for {
			assessments, next, err := tx.ListAssessments(ctx, filter, page)
			if err != nil {
				return err
			}
			if findings += len(assessments); findings > MaxExportFindings {
				return invalidf("scan policy %q has more than %d open findings, which is as many as one export holds: "+
					"export it resource by resource (resource_id)", policy.ID, MaxExportFindings)
			}
			if err := readRescorings(ctx, tx, assessments, rescorings); err != nil {
				return err
			}
			for i := range assessments {
				target, selected := at[assessments[i].ResourceID]
				if !selected {
					// The snapshot holds the selection and the assessments of one instant.
					return fmt.Errorf("an assessment of resource %d, which scan policy %q does not select", assessments[i].ResourceID, policy.ID)
				}
				finding, err := exportFinding(&assessments[i], triagePolicy, rescorings)
				if err != nil {
					return err
				}
				results[target].Findings = append(results[target].Findings, finding)
			}
			if next == "" {
				break
			}
			page.Token = next
		}
		for i := range reports {
			exportScanState(&results[i], &reports[i])
		}
		nameVersions(results)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// readRescorings adds the rescorings that decide the assessments and are not known yet.
func readRescorings(ctx context.Context, tx *store.Tx, assessments []store.Assessment, known map[string]*triage.Rescoring) error {
	var missing []string
	for i := range assessments {
		id := assessments[i].RescoringID
		if _, ok := known[id]; id != "" && !ok && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	read, err := tx.GetRescorings(ctx, missing)
	if err != nil {
		return err
	}
	for i := range read {
		known[read[i].ID] = &read[i].Rescoring
	}
	return nil
}

// exportFinding returns a stored assessment as a library that writes a format reads it:
// the finding, and what triage made of it, with the rescoring that decided.
func exportFinding(a *store.Assessment, policy triage.Policy, rescorings map[string]*triage.Rescoring) (exchange.Finding, error) {
	var data map[string]any
	if err := json.Unmarshal(a.Finding.Data, &data); err != nil {
		return exchange.Finding{}, fmt.Errorf("data of finding %d: %w", a.Finding.ID, err)
	}
	finding := exchange.Finding{
		Observation: triage.Observation{
			Finding:   triage.Finding{Type: a.Finding.Type, Data: data},
			Key:       a.Finding.Key,
			Platforms: a.Finding.Platforms,
		},
		Assessment: triage.Assessment{
			Severity:          a.Severity,
			SeverityValue:     a.SeverityValue,
			EffectiveSeverity: a.EffectiveSeverity,
			EffectiveValue:    a.EffectiveValue,
			Justification:     a.Justification,
			ExternalApplied:   a.ExternalApplied,
		},
		Scanner: a.Finding.Datasource,
	}
	if a.DueDate != nil {
		finding.Assessment.DueDate = *a.DueDate
	}
	if a.RescoringID != "" {
		finding.Assessment.Rescoring = rescorings[a.RescoringID]
		if finding.Assessment.Rescoring == nil {
			// Rescorings are never deleted; should one be gone all the same, the finding
			// still says that it was decided.
			finding.Assessment.Rescoring = &triage.Rescoring{ID: a.RescoringID}
		}
	}
	if a.External != nil {
		finding.Observation.Assessment = a.External.SourceAssessment()
		finding.Assessment.External = policy.ExternalFor(a.External.Source, finding.Observation.Assessment)
	}
	return finding, nil
}

// exportScanState says of a result whether its resource was scanned, by whom and on
// which platforms, and for one that was not, why.
//
// A resource counts as scanned when a scanner has scanned its artifact successfully or
// it has findings (an upload brings findings without a scan): the document then holds
// its findings, and its scanners are those that succeeded at least once, with the
// version and the vulnerability database of their last scan. Everything else is no
// statement that the resource is free of findings, and the document says so in the way
// of its format: a resource that may not be linked to its artifact, and one whose scans
// or tasks failed, is failed; one whose scans were skipped, and one nothing has scanned
// yet, is skipped.
func exportScanState(result *exchange.Result, report *store.PolicyResource) {
	for i := range report.LastScans {
		state := &report.LastScans[i]
		if state.SucceededAt == nil {
			continue
		}
		scanner := exchange.Scanner{Name: state.Scanner, Version: state.ScannerVersion}
		if state.DBUpdatedAt != nil {
			scanner.DBUpdatedAt = *state.DBUpdatedAt
		}
		result.Scanners = append(result.Scanners, scanner)
		for _, platform := range state.Platforms {
			if !slices.Contains(result.Platforms, platform) {
				result.Platforms = append(result.Platforms, platform)
			}
		}
	}
	slices.Sort(result.Platforms)
	if len(result.Scanners) > 0 || len(result.Findings) > 0 {
		result.Status = exchange.StatusSucceeded
		return
	}

	// Nobody scanned it: the scanners it waits for or failed with are named.
	named := func(scanner, version string) {
		if scanner != "" && !slices.ContainsFunc(result.Scanners, func(s exchange.Scanner) bool { return s.Name == scanner }) {
			result.Scanners = append(result.Scanners, exchange.Scanner{Name: scanner, Version: version})
		}
	}
	result.Status, result.Reason = exchange.StatusSkipped, "the resource is not scanned yet"
	for i := range report.LastScans {
		state := &report.LastScans[i]
		named(state.Scanner, state.ScannerVersion)
		switch state.Status {
		case store.ScanSkipped:
			result.Reason = "the scan of " + state.Scanner + " was skipped"
		case store.ScanFailed:
			result.Status, result.Reason = exchange.StatusFailed, "the last scan of "+state.Scanner+" failed"
		}
	}
	for i := range report.Tasks {
		task := &report.Tasks[i]
		named(task.Scanner, "")
		if task.State == store.TaskFailed {
			result.Status, result.Reason = exchange.StatusFailed, "the "+string(task.Kind)+" task failed"
			if task.Scanner != "" {
				result.Reason = "the " + string(task.Kind) + " task of " + task.Scanner + " failed"
			}
			if task.LastError != "" {
				result.Reason += ": " + task.LastError
			}
		}
	}
	if report.LinkError != "" {
		result.Status, result.Reason = exchange.StatusFailed, report.LinkError
	}
}

// nameVersions gives the scanners of results that are named without a version (the
// scanner of a task that waits, or of a scan that failed before the scanner said what it
// is) the version the same scanner has everywhere else in the results, when that is one
// version: a format that lists what a tool did per tool and version then lists the
// resources it has not scanned with the ones it has.
func nameVersions(results []exchange.Result) {
	versions := map[string]string{}
	several := map[string]bool{}
	for i := range results {
		for _, scanner := range results[i].Scanners {
			known, ok := versions[scanner.Name]
			switch {
			case scanner.Version == "":
			case !ok:
				versions[scanner.Name] = scanner.Version
			case known != scanner.Version:
				several[scanner.Name] = true
			}
		}
	}
	for i := range results {
		for j := range results[i].Scanners {
			scanner := &results[i].Scanners[j]
			if scanner.Version == "" && !several[scanner.Name] {
				scanner.Version = versions[scanner.Name]
			}
		}
	}
}
