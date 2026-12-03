package componentversion

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/cli/cmd/download/shared"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sbom"
	"ocm.software/open-component-model/bindings/go/scan/trivy"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// errNoSBOM is the reason a resource is skipped by a scanner that only reads SBOMs
// when there is none to give it.
var errNoSBOM = errors.New("no sbom available")

// vexRescorings are rescorings that come from a VEX document: what its statements say
// about the findings of a resource, at the scope the caller chose.
type vexRescorings struct {
	document *vex.Document
	scope    triage.Scope
}

// scanRun scans resources with one scanner and assesses what it finds.
type scanRun struct {
	logger       *slog.Logger
	scanner      scan.Scanner
	capabilities scan.Capabilities
	// sbomFrom takes the inventory of content for a scanner that only reads SBOMs. Nil
	// when the scanner takes content itself, or content is never scanned.
	sbomFrom             scan.Scanner
	sbomFromCapabilities scan.Capabilities
	mode                 scan.Mode
	policy               triage.Policy
	rescorings           []triage.Rescoring
	// vex, when set, is where the rescorings come from instead: they are worked out
	// per resource, from its findings.
	vex *vexRescorings
	// discoveredAt is when findings count as discovered: deadlines run from it.
	discoveredAt time.Time
	// source gives access to the resources of a component version.
	source func(component *componentVersion) scan.Source
}

// selectResourcesByType keeps the resources of the given types or, without types, of the types
// the scanner scans. A resource that was asked for by identity and is of no type the
// scanner scans stays, to be reported as skipped: leaving it out would look like
// nothing was found in it.
func (r *scanRun) selectResourcesByType(selected []selection, types []string) []selection {
	kept := make([]selection, 0, len(selected))
	for _, sel := range selected {
		switch {
		case len(types) > 0:
			if !slices.Contains(types, sel.resource.Type) {
				continue
			}
		case !r.capabilities.AcceptsResourceType(sel.resource.Type):
			if !sel.explicit {
				r.logger.Debug("resource is of no type the scanner scans",
					slog.String("resource", sel.resource.ToIdentity().String()), slog.String("type", sel.resource.Type))
				continue
			}
			sel.skip = fmt.Sprintf("scanner %q does not scan resources of type %q", r.capabilities.Name, sel.resource.Type)
		}
		kept = append(kept, sel)
	}
	return kept
}

// scanAndAssessResource scans one resource and assesses its findings. What goes wrong is part of the
// result.
func (r *scanRun) scanAndAssessResource(ctx context.Context, sel selection) exchange.Result {
	component := sel.component.descriptor.Component
	res := exchange.Result{
		Resource: scan.FromDescriptor(component.Name, component.Version, sel.resource),
		Scanners: []exchange.Scanner{{Name: r.capabilities.Name, Version: r.capabilities.Version, DBUpdatedAt: r.capabilities.DBUpdatedAt}},
	}
	logger := r.logger.With(
		slog.String("component", component.Name+":"+component.Version),
		slog.String("resource", sel.resource.ToIdentity().String()))
	if sel.skip != "" {
		res.Status, res.Reason = exchange.StatusSkipped, sel.skip
		return res
	}

	logger.Info("scanning resource", slog.String("scanner", r.capabilities.Name))
	report, target, err := r.scanResource(ctx, sel, res.Resource)
	res.Target = target.Kind
	switch {
	case err == nil:
	case errors.Is(err, scan.ErrSkipped), errors.Is(err, scan.ErrUnsupported), errors.Is(err, errNoSBOM):
		res.Status, res.Reason = exchange.StatusSkipped, err.Error()
		logger.Info("resource was skipped", slog.String("reason", res.Reason))
		return res
	default:
		return r.markResultFailed(logger, res, err)
	}
	res.Platforms = scannedPlatforms(report, target)

	observations, uncategorisable, err := triage.Observations(report)
	if err != nil {
		return r.markResultFailed(logger, res, fmt.Errorf("scanner %q returned a report that cannot be read: %w", r.capabilities.Name, err))
	}
	rescorings := r.rescorings
	if r.vex != nil {
		findings := make([]triage.Finding, len(observations))
		for i := range observations {
			findings[i] = observations[i].Finding
		}
		rescorings, _, err = r.vex.document.RescoringsFor(findings, vex.Conversion{
			Policy:   r.policy,
			Scope:    triage.ScopeFor(res.Resource, r.vex.scope),
			Resource: &res.Resource,
		})
		if err != nil {
			return r.markResultFailed(logger, res, fmt.Errorf("applying the VEX document failed: %w", err))
		}
	}
	for i := range observations {
		observation := &observations[i]
		external := r.policy.ExternalFor(r.capabilities.Name, observation.Assessment)
		assessment, reported, err := r.policy.Assess(res.Resource, observation.Finding, rescorings, external, r.discoveredAt)
		if err != nil {
			return r.markResultFailed(logger, res, err)
		}
		if reported {
			res.Findings = append(res.Findings, exchange.Finding{Observation: *observation, Assessment: assessment, Scanner: r.capabilities.Name})
		}
	}
	res.Status = exchange.StatusSucceeded
	logger.Info("resource was scanned",
		slog.String("target", string(res.Target)),
		slog.Int("findings", len(res.Findings)),
		// What the scanner found and the triage policy does not report.
		slog.Int("not_reported", len(observations)-len(res.Findings)+uncategorisable),
		slog.String("unrated", cmp.Or(report.Details[scan.DetailUnratedVulnerabilities], "0")))
	return res
}

func (r *scanRun) markResultFailed(logger *slog.Logger, res exchange.Result, err error) exchange.Result {
	res.Status, res.Reason = exchange.StatusFailed, err.Error()
	if errors.Is(err, trivy.ErrJavaDBRequired) {
		// What trivy says about it helps nobody: say what to do.
		res.Reason = fmt.Sprintf("trivy needs its Java index database to scan this resource: run the command with --%s to download it (about 1 GiB)", FlagJavaDB)
	}
	logger.Error("resource failed to scan", slog.String("reason", res.Reason), slog.String("error", err.Error()))
	return res
}

// scanResource has the resource scanned and returns the report with the target the scanner
// was given.
func (r *scanRun) scanResource(ctx context.Context, sel selection, resource scan.Resource) (*scan.Report, scan.Target, error) {
	target, err := scan.Prepare(ctx, r.source(sel.component), sel.resource, r.mode)
	if err != nil {
		return nil, scan.Target{}, err
	}
	if r.capabilities.SBOMOnly() && target.Kind != scan.TargetKindSBOM {
		if target, err = r.scanContentForSBOMs(ctx, resource, target); err != nil {
			return nil, scan.Target{}, err
		}
	}
	report, err := r.scanner.Scan(ctx, scan.Request{Resource: resource, Target: target})
	if err != nil {
		return nil, target, err
	}
	return report, target, nil
}

// scanContentForSBOMs turns content into the SBOMs a scanner that only reads SBOMs can scan: it
// has the other scanner scan the content and takes the SBOM of every platform from its
// report. The findings of that scan are not used.
//
// The error matches errNoSBOM when the other scanner cannot give an SBOM for every
// platform.
func (r *scanRun) scanContentForSBOMs(ctx context.Context, resource scan.Resource, content scan.Target) (scan.Target, error) {
	from := r.sbomFromCapabilities
	switch {
	case r.sbomFrom == nil, from.SBOMOnly():
		return scan.Target{}, fmt.Errorf("%w: scanner %q only reads SBOMs itself", errNoSBOM, from.Name)
	case !from.AcceptsResourceType(resource.Type):
		return scan.Target{}, fmt.Errorf("%w: scanner %q does not scan resources of type %q", errNoSBOM, from.Name, resource.Type)
	case !from.AcceptsTarget(content.Kind):
		return scan.Target{}, fmt.Errorf("%w: scanner %q does not scan a target of kind %q", errNoSBOM, from.Name, content.Kind)
	}

	report, err := r.sbomFrom.Scan(ctx, scan.Request{Resource: resource, Target: content})
	if err != nil {
		return scan.Target{}, fmt.Errorf("scanner %q, taking the inventory: %w", from.Name, err)
	}
	target, err := scan.SBOMTarget(report.Results)
	switch {
	case errors.Is(err, scan.ErrSBOMNotAvailable):
		return scan.Target{}, fmt.Errorf("%w: scanner %q: %w", errNoSBOM, from.Name, err)
	case err != nil:
		return scan.Target{}, fmt.Errorf("scanner %q, taking the inventory: %w", from.Name, err)
	}
	return target, nil
}

// scannedPlatforms returns the platforms that were scanned, sorted: those the report
// has results for, or the platforms of the SBOMs that were scanned when the scanner
// attributes its findings to none. It is empty for content without platforms.
func scannedPlatforms(report *scan.Report, target scan.Target) []string {
	platforms := make([]string, 0, len(report.Results))
	for i := range report.Results {
		if platform := report.Results[i].Platform; platform != "" {
			platforms = append(platforms, platform)
		}
	}
	if len(platforms) == 0 {
		for i := range target.Parts {
			if platform := target.Parts[i].Platform; platform != "" {
				platforms = append(platforms, platform)
			}
		}
	}
	slices.Sort(platforms)
	return slices.Compact(platforms)
}

// source gives the scan library access to the resources of one component version, with
// the plugins and credentials of the CLI.
type source struct {
	pluginManager   *manager.PluginManager
	credentialGraph credentials.Resolver
	logger          *slog.Logger
	component       *componentVersion
}

var _ scan.Source = (*source)(nil)

func (s *source) Download(ctx context.Context, res *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	return shared.DownloadResourceData(ctx, s.pluginManager, s.credentialGraph, s.component.descriptor, s.component.repository, res)
}

// SBOMs returns the SBOMs describing the resource when they cover every platform of it.
// None at all is no error; SBOMs for some platforms only are the error the discovery
// returns for that.
func (s *source) SBOMs(ctx context.Context, res *descriptor.Resource) ([]repository.SBOM, error) {
	sboms, err := shared.DiscoverSBOMs(ctx, s.pluginManager, s.credentialGraph, s.logger,
		s.component.repository, s.component.descriptor, res,
		repository.WithAllSBOMPlatforms(),
		repository.WithCompleteSBOMCoverage(),
		repository.WithSBOMPredicateTypes(repository.PredicateTypeCycloneDX, repository.PredicateTypeSPDX),
	)
	if errors.Is(err, sbom.ErrNoSBOM) {
		return nil, nil
	}
	return sboms, err
}
