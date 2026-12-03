package service

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// MaxParts is the largest number of parts the target of one scan request may have. An
// sbom target has one part per platform of the artifact.
const MaxParts = 64

// validateTarget checks the shape every scan target has, on both ends of the contract.
func validateTarget(kind scan.TargetKind, parts int) error {
	switch {
	case !kind.Valid():
		return fmt.Errorf("unknown target kind %q", kind)
	case parts == 0:
		return errors.New("target has no parts")
	case parts > MaxParts:
		return fmt.Errorf("target has %d parts, at most %d are allowed", parts, MaxParts)
	case kind != scan.TargetKindSBOM && parts != 1:
		return fmt.Errorf("a target of kind %q has exactly one part, got %d", kind, parts)
	default:
		return nil
	}
}

// validateResource checks the members of a resource the contract requires, on both ends
// of the contract. A kind that is not given means a resource.
func validateResource(name, resourceType, kind string) error {
	if name == "" || resourceType == "" {
		return errors.New("resource name and type are required")
	}
	if !scan.ValidKind(kind) {
		return fmt.Errorf("unknown resource kind %q, must be one of %q, %q, %q", kind, scan.KindResource, scan.KindSource, scan.KindRuntime)
	}
	return nil
}

func toWireRequest(req scan.Request) (servicev1.ScanRequest, error) {
	if err := validateResource(req.Resource.Name, req.Resource.Type, req.Resource.Kind); err != nil {
		return servicev1.ScanRequest{}, err
	}
	if err := validateTarget(req.Target.Kind, len(req.Target.Parts)); err != nil {
		return servicev1.ScanRequest{}, err
	}
	parts := make([]servicev1.TargetPart, len(req.Target.Parts))
	for i, part := range req.Target.Parts {
		parts[i] = servicev1.TargetPart{Platform: part.Platform, MediaType: part.MediaType}
		if req.Target.Kind == scan.TargetKindReference {
			reference, err := toWireReference(part)
			if err != nil {
				return servicev1.ScanRequest{}, fmt.Errorf("target part %d: %w", i, err)
			}
			parts[i].Reference = reference
			continue
		}
		switch {
		case part.Reference != nil:
			return servicev1.ScanRequest{}, fmt.Errorf("target part %d of a target of kind %q names a reference", i, req.Target.Kind)
		case part.Content == nil:
			return servicev1.ScanRequest{}, fmt.Errorf("target part %d has no content", i)
		}
	}
	return servicev1.ScanRequest{
		Resource: servicev1.Resource{
			ComponentName:    req.Resource.ComponentName,
			ComponentVersion: req.Resource.ComponentVersion,
			Name:             req.Resource.Name,
			Version:          req.Resource.Version,
			Type:             req.Resource.Type,
			ExtraIdentity:    req.Resource.ExtraIdentity,
			Digest:           req.Resource.Digest,
			Kind:             servicev1.ResourceKind(req.Resource.Kind),
		},
		Target: servicev1.ScanTarget{Kind: servicev1.TargetKind(req.Target.Kind), Parts: parts},
	}, nil
}

// toWireReference returns the reference of the part of a reference target as it is
// sent: where the content is fetched from and what the scanner authenticates with.
func toWireReference(part scan.Part) (*servicev1.ContentReference, error) {
	switch {
	case part.Reference == nil:
		return nil, errors.New("the part of a reference target names no reference")
	case part.Content != nil:
		return nil, errors.New("the part of a reference target has content as well")
	}
	if err := part.Reference.Validate(); err != nil {
		return nil, err
	}
	reference := &servicev1.ContentReference{Oci: part.Reference.OCI, URL: part.Reference.URL, Digest: part.Reference.Digest}
	if credential := part.Reference.Credential; credential != nil {
		reference.Credential = &servicev1.FetchCredential{BearerToken: credential.BearerToken, ExpiresAt: toWireTime(credential.ExpiresAt)}
	}
	return reference, nil
}

// fromWireReference returns the reference a part of a reference target was sent with,
// checked as the caller checked it.
func fromWireReference(part servicev1.TargetPart) (*scan.Reference, error) {
	if part.Reference == nil {
		return nil, errors.New("the part of a reference target names no reference")
	}
	reference := &scan.Reference{OCI: part.Reference.Oci, URL: part.Reference.URL, Digest: part.Reference.Digest}
	if credential := part.Reference.Credential; credential != nil {
		reference.Credential = &scan.Credential{BearerToken: credential.BearerToken, ExpiresAt: fromWireTime(credential.ExpiresAt)}
	}
	if err := reference.Validate(); err != nil {
		return nil, err
	}
	return reference, nil
}

func fromWireResource(r servicev1.Resource) scan.Resource {
	return scan.Resource{
		ComponentName:    r.ComponentName,
		ComponentVersion: r.ComponentVersion,
		Name:             r.Name,
		Version:          r.Version,
		Type:             r.Type,
		ExtraIdentity:    r.ExtraIdentity,
		Digest:           r.Digest,
		Kind:             string(r.Kind),
	}
}

func toWireCapabilities(c scan.Capabilities, maxConcurrent int) servicev1.Capabilities {
	// finding_types is required by the contract: never null, whatever the scanner returns.
	findingTypes := make([]string, len(c.FindingTypes))
	for i, t := range c.FindingTypes {
		findingTypes[i] = string(t)
	}
	targetKinds := make([]string, len(c.TargetKinds))
	for i, k := range c.TargetKinds {
		targetKinds[i] = string(k)
	}
	return servicev1.Capabilities{
		Name:               c.Name,
		Version:            c.Version,
		DBUpdatedAt:        toWireTime(c.DBUpdatedAt),
		FindingTypes:       findingTypes,
		ResourceTypes:      c.ResourceTypes,
		TargetKinds:        targetKinds,
		ChangeFeed:         c.ChangeFeed,
		Writeback:          c.Writeback,
		MaxConcurrentScans: maxConcurrent,
	}
}

func fromWireCapabilities(c servicev1.Capabilities) (*scan.Capabilities, error) {
	if c.Name == "" {
		return nil, errors.New("capabilities have no name")
	}
	out := &scan.Capabilities{
		Name:          c.Name,
		Version:       c.Version,
		DBUpdatedAt:   fromWireTime(c.DBUpdatedAt),
		ResourceTypes: c.ResourceTypes,
		ChangeFeed:    c.ChangeFeed,
		Writeback:     c.Writeback,
	}
	for _, t := range c.FindingTypes {
		out.FindingTypes = append(out.FindingTypes, scan.FindingType(t))
	}
	// Kinds this version does not know are kept: they only ever compare unequal.
	for _, k := range c.TargetKinds {
		out.TargetKinds = append(out.TargetKinds, scan.TargetKind(k))
	}
	return out, nil
}

// ValidateReport checks a report against the scanner contract. It is the one check
// both ends of the contract apply: a scanner service to the report of its scanner
// before it answers, and a caller to the report it was answered with.
//
// Always checked: the target kind exists; there is at least one result, and exactly one
// for an archive or file target; a vulnerability has package_name, package_version and
// cve, a cvss_score between 0 and 10, a severity in upper case and a cvss_vector
// without its "CVSS:" prefix; any other finding has a type other than the vulnerability
// type and a JSON object as data; an SBOM has a known format and a JSON object as
// document.
//
// target is the target of the request the report answers, nil when it is not known,
// for example for a report a scanner pushes. With it the report must be about a target
// of that kind, the results of an sbom target must be one per part, in part order,
// each with the platform of its part, or exactly one without a platform, and a
// reference target that names a URL has exactly one result.
//
// declared are the finding types the capabilities of the scanner declare, nil when
// they are not known. With them the report must hold no finding of another type.
func ValidateReport(r *scan.Report, target *scan.Target, declared []scan.FindingType) error {
	switch {
	case r == nil:
		return errors.New("no report")
	case !r.Target.Valid():
		return fmt.Errorf("unknown target kind %q", r.Target)
	case len(r.Results) == 0:
		return errors.New("report has no results")
	case (r.Target == scan.TargetKindArchive || r.Target == scan.TargetKindFile) && len(r.Results) != 1:
		return fmt.Errorf("a report for a target of kind %q has exactly one result, got %d", r.Target, len(r.Results))
	}
	if target != nil {
		if r.Target != target.Kind {
			return fmt.Errorf("the report is for a target of kind %q, the request was for one of kind %q", r.Target, target.Kind)
		}
		if err := validateSBOMResults(r, target); err != nil {
			return err
		}
		if target.Kind == scan.TargetKindReference && len(target.Parts) == 1 && target.Parts[0].Reference != nil &&
			target.Parts[0].Reference.URL != "" && len(r.Results) != 1 {
			return fmt.Errorf("a report for a reference by URL has exactly one result, got %d", len(r.Results))
		}
	}
	for i := range r.Results {
		result := &r.Results[i]
		if len(result.Vulnerabilities) > 0 && declared != nil && !slices.Contains(declared, scan.FindingTypeVulnerability) {
			return fmt.Errorf("result %d: findings of type %q, which the scanner does not declare", i, scan.FindingTypeVulnerability)
		}
		for j := range result.Vulnerabilities {
			if err := validateVulnerability(&result.Vulnerabilities[j]); err != nil {
				return fmt.Errorf("result %d: vulnerability %d: %w", i, j, err)
			}
		}
		for j := range result.Other {
			finding := &result.Other[j]
			switch {
			case finding.Type == "":
				return fmt.Errorf("result %d: finding %d: finding has no type", i, j)
			case finding.Type == scan.FindingTypeVulnerability:
				return fmt.Errorf("result %d: finding %d: a finding of type %q is reported as a vulnerability", i, j, finding.Type)
			case finding.Data.Kind() != jsontext.KindBeginObject:
				return fmt.Errorf("result %d: finding %d: data of a finding of type %q is not a JSON object", i, j, finding.Type)
			case declared != nil && !slices.Contains(declared, finding.Type):
				return fmt.Errorf("result %d: finding %d: type %q, which the scanner does not declare", i, j, finding.Type)
			}
		}
		if sbom := result.SBOM; sbom != nil {
			if sbom.MediaType() == "" {
				return fmt.Errorf("result %d: unknown sbom format %q", i, sbom.Format)
			}
			if jsontext.Value(sbom.Document).Kind() != jsontext.KindBeginObject {
				return fmt.Errorf("result %d: sbom document is not a JSON object", i)
			}
		}
	}
	return nil
}

// validateSBOMResults checks that the results of a report for an sbom target follow the
// parts of that target.
func validateSBOMResults(r *scan.Report, target *scan.Target) error {
	if target.Kind != scan.TargetKindSBOM {
		return nil
	}
	if len(r.Results) == 1 && r.Results[0].Platform == "" {
		// One result for every part, from a scanner that attributes findings to no
		// platform; it is also the one result of one part without a platform.
		return nil
	}
	if len(r.Results) != len(target.Parts) {
		return fmt.Errorf("the sbom target has %d parts, the report has %d results: it must have one per part, or one without a platform",
			len(target.Parts), len(r.Results))
	}
	for i := range r.Results {
		if r.Results[i].Platform != target.Parts[i].Platform {
			return fmt.Errorf("result %d is for platform %q, part %d of the sbom target is for %q", i, r.Results[i].Platform, i, target.Parts[i].Platform)
		}
	}
	return nil
}

// validateVulnerability checks a vulnerability against the VulnerabilityData schema of
// the contract.
func validateVulnerability(v *scan.VulnerabilityFinding) error {
	switch {
	case v.PackageName == "" || v.PackageVersion == "" || v.CVE == "":
		return errors.New("a vulnerability needs package_name, package_version and cve")
	case v.CVSSScore != nil && (*v.CVSSScore < 0 || *v.CVSSScore > 10 || math.IsNaN(*v.CVSSScore)):
		return fmt.Errorf("cvss_score %v of %s is not between 0 and 10", *v.CVSSScore, v.CVE)
	case v.Severity != strings.ToUpper(v.Severity):
		return fmt.Errorf("severity %q of %s is not in upper case", v.Severity, v.CVE)
	case strings.HasPrefix(v.CVSSVector, "CVSS:"):
		return fmt.Errorf("cvss_vector %q of %s has its prefix", v.CVSSVector, v.CVE)
	default:
		return nil
	}
}

// validateChanges checks an answer of a change feed, on both ends of the contract.
func validateChanges(digests []string, next string) error {
	if next == "" {
		return errors.New("the change feed returned no next cursor")
	}
	if slices.Contains(digests, "") {
		return errors.New("the change feed returned an empty digest")
	}
	return nil
}

const (
	// MaxAssessments is the largest number of assessments one request to write
	// assessments back may hold. A caller with more sends several requests.
	MaxAssessments = 1000
	// MaxAssessmentsRequestSize is the largest body of such a request the handler reads.
	MaxAssessmentsRequestSize = 8 << 20
)

// validateDecisions checks what every request to write assessments back has, on both
// ends of the contract.
func validateDecisions(digest string, decisions []scan.AssessmentDecision) error {
	switch {
	case digest == "":
		return errors.New("the digest of the artifact is required")
	case len(decisions) == 0:
		return errors.New("the request has no assessments")
	case len(decisions) > MaxAssessments:
		return fmt.Errorf("the request has %d assessments, at most %d are allowed", len(decisions), MaxAssessments)
	}
	for i := range decisions {
		switch decision := &decisions[i]; {
		case decision.Type == "":
			return fmt.Errorf("assessment %d: the finding has no type", i)
		case decision.Data.Kind() != jsontext.KindBeginObject:
			return fmt.Errorf("assessment %d: the data of the finding of type %q is not a JSON object", i, decision.Type)
		}
	}
	return nil
}

// validateAssessmentResults checks the answer to a request to write assessments back,
// on both ends of the contract: one result per decision, each with a defined outcome.
func validateAssessmentResults(results []scan.AssessmentResult, decisions int) error {
	if len(results) != decisions {
		return fmt.Errorf("%d results for %d assessments: there must be one for each, in their order", len(results), decisions)
	}
	for i := range results {
		if !results[i].Outcome.Valid() {
			return fmt.Errorf("result %d: unknown outcome %q", i, results[i].Outcome)
		}
	}
	return nil
}

func toWireAssessments(resource scan.Resource, decisions []scan.AssessmentDecision) (*servicev1.AssessmentsRequest, error) {
	if err := validateDecisions(resource.Digest, decisions); err != nil {
		return nil, err
	}
	request := &servicev1.AssessmentsRequest{
		Digest:      resource.Digest,
		Assessments: make([]servicev1.AssessmentDecision, len(decisions)),
	}
	// A usage is context, and sent when the caller knows one: a resource has a name
	// and a type.
	if resource.Name != "" || resource.Type != "" {
		if err := validateResource(resource.Name, resource.Type, resource.Kind); err != nil {
			return nil, err
		}
		request.Resource = &servicev1.Resource{
			ComponentName:    resource.ComponentName,
			ComponentVersion: resource.ComponentVersion,
			Name:             resource.Name,
			Version:          resource.Version,
			Type:             resource.Type,
			ExtraIdentity:    resource.ExtraIdentity,
			Digest:           resource.Digest,
			Kind:             servicev1.ResourceKind(resource.Kind),
		}
	}
	for i := range decisions {
		decision := &decisions[i]
		request.Assessments[i] = servicev1.AssessmentDecision{
			Finding: servicev1.Finding{Type: string(decision.Type), Data: decision.Data},
			Status:  decision.Status,
			Comment: decision.Comment,
		}
	}
	return request, nil
}

func fromWireAssessments(request *servicev1.AssessmentsRequest) (scan.Resource, []scan.AssessmentDecision, error) {
	var resource scan.Resource
	if request.Resource != nil {
		if err := validateResource(request.Resource.Name, request.Resource.Type, string(request.Resource.Kind)); err != nil {
			return scan.Resource{}, nil, err
		}
		if digest := request.Resource.Digest; digest != "" && digest != request.Digest {
			return scan.Resource{}, nil, fmt.Errorf("the resource has the digest %q, the request is for %q", digest, request.Digest)
		}
		resource = fromWireResource(*request.Resource)
	}
	resource.Digest = request.Digest
	decisions := make([]scan.AssessmentDecision, len(request.Assessments))
	for i := range request.Assessments {
		assessment := &request.Assessments[i]
		decisions[i] = scan.AssessmentDecision{
			Type:    scan.FindingType(assessment.Finding.Type),
			Data:    assessment.Finding.Data,
			Status:  assessment.Status,
			Comment: assessment.Comment,
		}
	}
	if err := validateDecisions(resource.Digest, decisions); err != nil {
		return scan.Resource{}, nil, err
	}
	return resource, decisions, nil
}

func toWireAssessmentResults(results []scan.AssessmentResult) servicev1.AssessmentsResult {
	// results is required by the contract: never null.
	out := servicev1.AssessmentsResult{Results: make([]servicev1.AssessmentResult, len(results))}
	for i, result := range results {
		out.Results[i] = servicev1.AssessmentResult{Result: servicev1.AssessmentOutcome(result.Outcome), Message: result.Message}
	}
	return out
}

func fromWireAssessmentResults(results servicev1.AssessmentsResult) []scan.AssessmentResult {
	out := make([]scan.AssessmentResult, len(results.Results))
	for i, result := range results.Results {
		out[i] = scan.AssessmentResult{Outcome: scan.AssessmentOutcome(result.Result), Message: result.Message}
	}
	return out
}

// ReportToWire converts a report into the form of the scanner contract. It fails for a
// report that breaks the contract ([ValidateReport] without a target and without
// declared finding types).
func ReportToWire(r *scan.Report) (*servicev1.ScanReport, error) {
	if err := ValidateReport(r, nil, nil); err != nil {
		return nil, err
	}
	return toWireReport(r)
}

// toWireReport converts a report that has been validated.
func toWireReport(r *scan.Report) (*servicev1.ScanReport, error) {
	out := &servicev1.ScanReport{
		Target:         servicev1.TargetKind(r.Target),
		Results:        make([]servicev1.PlatformResult, len(r.Results)),
		ScannerVersion: r.ScannerVersion,
		DBUpdatedAt:    toWireTime(r.DBUpdatedAt),
		StartedAt:      r.StartedAt,
		FinishedAt:     r.FinishedAt,
		Details:        r.Details,
	}
	for i := range r.Results {
		result := &r.Results[i]
		findings := make([]servicev1.Finding, 0, len(result.Vulnerabilities)+len(result.Other))
		for j := range result.Vulnerabilities {
			vulnerability := &result.Vulnerabilities[j]
			data, err := plugins.MarshalJSON(vulnerability)
			if err != nil {
				return nil, fmt.Errorf("result %d: vulnerability %d: %w", i, j, err)
			}
			findings = append(findings, servicev1.Finding{
				Type:       string(scan.FindingTypeVulnerability),
				Data:       data,
				Assessment: toWireAssessment(vulnerability.Assessment),
			})
		}
		for j := range result.Other {
			finding := &result.Other[j]
			findings = append(findings, servicev1.Finding{
				Type:       string(finding.Type),
				Data:       finding.Data,
				Assessment: toWireAssessment(finding.Assessment),
			})
		}
		out.Results[i] = servicev1.PlatformResult{Platform: result.Platform, Digest: result.Digest, Findings: findings}
		if result.SBOM != nil {
			out.Results[i].Sbom = &servicev1.SBOM{Format: servicev1.SBOMFormat(result.SBOM.Format), Document: result.SBOM.Document}
		}
	}
	return out, nil
}

// ReportFromWire converts a report in the form of the scanner contract, as a scanner
// service answers with it or pushes it. It fails for a report that breaks the contract
// ([ValidateReport] without a target and without declared finding types): a scanner
// service may be any implementation. A caller that knows the request the report
// answers, or what the scanner declares, validates the result once more with them.
//
// The result refers to the data of r.
func ReportFromWire(r *servicev1.ScanReport) (*scan.Report, error) {
	report, err := fromWireReport(r)
	if err != nil {
		return nil, err
	}
	if err := ValidateReport(report, nil, nil); err != nil {
		return nil, err
	}
	return report, nil
}

// fromWireReport converts a report without validating the result.
func fromWireReport(r *servicev1.ScanReport) (*scan.Report, error) {
	if r == nil {
		return nil, errors.New("no report")
	}
	out := &scan.Report{
		Target:         scan.TargetKind(r.Target),
		Results:        make([]scan.PlatformResult, len(r.Results)),
		ScannerVersion: r.ScannerVersion,
		DBUpdatedAt:    fromWireTime(r.DBUpdatedAt),
		Details:        r.Details,
		StartedAt:      r.StartedAt,
		FinishedAt:     r.FinishedAt,
	}
	for i := range r.Results {
		result := &r.Results[i]
		converted := scan.PlatformResult{Platform: result.Platform, Digest: result.Digest}
		for j := range result.Findings {
			finding := &result.Findings[j]
			if finding.Type != string(scan.FindingTypeVulnerability) {
				converted.Other = append(converted.Other, scan.Finding{
					Type:       scan.FindingType(finding.Type),
					Data:       finding.Data,
					Assessment: fromWireAssessment(finding.Assessment),
				})
				continue
			}
			var vulnerability scan.VulnerabilityFinding
			if err := json.Unmarshal(finding.Data, &vulnerability); err != nil {
				return nil, fmt.Errorf("result %d: finding %d: %w", i, j, err)
			}
			vulnerability.Assessment = fromWireAssessment(finding.Assessment)
			converted.Vulnerabilities = append(converted.Vulnerabilities, vulnerability)
		}
		if result.Sbom != nil {
			converted.SBOM = &scan.SBOM{Format: string(result.Sbom.Format), Document: result.Sbom.Document}
		}
		out.Results[i] = converted
	}
	return out, nil
}

func toWireAssessment(a *scan.SourceAssessment) *servicev1.SourceAssessment {
	if a == nil {
		return nil
	}
	return &servicev1.SourceAssessment{
		Status:    a.Status,
		Comment:   a.Comment,
		Automated: a.Automated,
		UpdatedAt: toWireTime(a.UpdatedAt),
		Raw:       a.Raw,
	}
}

func fromWireAssessment(a *servicev1.SourceAssessment) *scan.SourceAssessment {
	if a == nil {
		return nil
	}
	return &scan.SourceAssessment{
		Status:    a.Status,
		Comment:   a.Comment,
		Automated: a.Automated,
		UpdatedAt: fromWireTime(a.UpdatedAt),
		Raw:       a.Raw,
	}
}

// toWireTime maps the zero time, which means "none", to an absent member.
func toWireTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func fromWireTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
