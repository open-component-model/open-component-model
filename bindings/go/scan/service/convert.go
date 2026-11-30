package service

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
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
		if part.Content == nil {
			return servicev1.ScanRequest{}, fmt.Errorf("target part %d has no content", i)
		}
		parts[i] = servicev1.TargetPart{Platform: part.Platform, MediaType: part.MediaType}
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

// toWireReport converts the report of a scanner. It fails for a report that breaks the
// contract, so that a faulty scanner is noticed where it runs.
func toWireReport(r *scan.Report) (*servicev1.ScanReport, error) {
	switch {
	case r == nil:
		return nil, errors.New("no report")
	case !r.Target.Valid():
		return nil, fmt.Errorf("unknown target kind %q", r.Target)
	case len(r.Results) == 0:
		return nil, errors.New("report has no results")
	}
	out := &servicev1.ScanReport{
		Target:      servicev1.TargetKind(r.Target),
		Results:     make([]servicev1.PlatformResult, len(r.Results)),
		DBUpdatedAt: toWireTime(r.DBUpdatedAt),
		StartedAt:   r.StartedAt,
		FinishedAt:  r.FinishedAt,
		Details:     r.Details,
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
			if err := validateOtherFinding(string(finding.Type), finding.Data); err != nil {
				return nil, fmt.Errorf("result %d: finding %d: %w", i, j, err)
			}
			findings = append(findings, servicev1.Finding{
				Type:       string(finding.Type),
				Data:       finding.Data,
				Assessment: toWireAssessment(finding.Assessment),
			})
		}
		out.Results[i] = servicev1.PlatformResult{Platform: result.Platform, Digest: result.Digest, Findings: findings}
		if result.SBOM != nil {
			sbom := &servicev1.SBOM{Format: servicev1.SBOMFormat(result.SBOM.Format), Document: result.SBOM.Document}
			if err := validateSBOM(sbom); err != nil {
				return nil, fmt.Errorf("result %d: %w", i, err)
			}
			out.Results[i].Sbom = sbom
		}
	}
	return out, nil
}

// fromWireReport converts the report a scanner service answered with. It fails for a
// report that breaks the contract: a scanner service may be any implementation.
func fromWireReport(r *servicev1.ScanReport) (*scan.Report, error) {
	switch {
	case !r.Target.Valid():
		return nil, fmt.Errorf("unknown target kind %q", r.Target)
	case len(r.Results) == 0:
		return nil, errors.New("report has no results")
	}
	out := &scan.Report{
		Target:      scan.TargetKind(r.Target),
		Results:     make([]scan.PlatformResult, len(r.Results)),
		DBUpdatedAt: fromWireTime(r.DBUpdatedAt),
		Details:     r.Details,
		StartedAt:   r.StartedAt,
		FinishedAt:  r.FinishedAt,
	}
	for i := range r.Results {
		result := &r.Results[i]
		converted := scan.PlatformResult{Platform: result.Platform, Digest: result.Digest}
		for j := range result.Findings {
			finding := &result.Findings[j]
			if finding.Type != string(scan.FindingTypeVulnerability) {
				if err := validateOtherFinding(finding.Type, finding.Data); err != nil {
					return nil, fmt.Errorf("result %d: finding %d: %w", i, j, err)
				}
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
			if vulnerability.PackageName == "" || vulnerability.PackageVersion == "" || vulnerability.CVE == "" {
				return nil, fmt.Errorf("result %d: finding %d: a vulnerability needs package_name, package_version and cve", i, j)
			}
			vulnerability.Assessment = fromWireAssessment(finding.Assessment)
			converted.Vulnerabilities = append(converted.Vulnerabilities, vulnerability)
		}
		if result.Sbom != nil {
			if err := validateSBOM(result.Sbom); err != nil {
				return nil, fmt.Errorf("result %d: %w", i, err)
			}
			converted.SBOM = &scan.SBOM{Format: string(result.Sbom.Format), Document: result.Sbom.Document}
		}
		out.Results[i] = converted
	}
	return out, nil
}

// validateOtherFinding checks a finding that is not a vulnerability. Vulnerabilities have
// a typed form and are never carried as such a finding.
func validateOtherFinding(findingType string, data jsontext.Value) error {
	switch {
	case findingType == "":
		return errors.New("finding has no type")
	case findingType == string(scan.FindingTypeVulnerability):
		return fmt.Errorf("a finding of type %q is reported as a vulnerability", findingType)
	case data.Kind() != jsontext.KindBeginObject:
		return fmt.Errorf("data of a finding of type %q is not a JSON object", findingType)
	default:
		return nil
	}
}

func validateSBOM(sbom *servicev1.SBOM) error {
	if !sbom.Format.Valid() {
		return fmt.Errorf("unknown sbom format %q", sbom.Format)
	}
	if sbom.Document.Kind() != jsontext.KindBeginObject {
		return errors.New("sbom document is not a JSON object")
	}
	return nil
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
