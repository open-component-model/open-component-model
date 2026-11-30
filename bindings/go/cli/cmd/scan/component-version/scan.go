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
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/cli/cmd/download/shared"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sbom"
	"ocm.software/open-component-model/bindings/go/scan/trivy"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Status of the scan of a resource.
const (
	// statusSucceeded: the resource was scanned and its findings were assessed.
	statusSucceeded = "succeeded"
	// statusSkipped: the resource is not something the scanner scans.
	statusSkipped = "skipped"
	// statusFailed: the resource should have been scanned and was not.
	statusFailed = "failed"
)

// errNoSBOM is the reason a resource is skipped by a scanner that only reads SBOMs
// when there is none to give it.
var errNoSBOM = errors.New("no sbom available")

// result is the outcome of the scan of one resource.
type result struct {
	// resource is the usage that was scanned.
	resource scan.Resource
	// target is the kind of target the scanner was given, "" when it did not get
	// that far.
	target scan.TargetKind
	// platforms are the platforms that were scanned, empty for content without.
	platforms []string
	status    string
	// reason says why the resource was skipped or failed.
	reason string
	// findings are the findings the triage policy reports.
	findings []finding
}

// finding is a finding and its effective state in the usage it was found in.
type finding struct {
	observation triage.Observation
	assessment  triage.Assessment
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
	// discoveredAt is when findings count as discovered: deadlines run from it.
	discoveredAt time.Time
	// source gives access to the resources of a component version.
	source func(component *componentVersion) scan.Source
}

// selectByType keeps the resources of the given types or, without types, of the types
// the scanner scans. A resource that was asked for by identity and is of no type the
// scanner scans stays, to be reported as skipped: leaving it out would look like
// nothing was found in it.
func (r *scanRun) selectByType(selected []selection, types []string) []selection {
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

// scan scans one resource and assesses its findings. What goes wrong is part of the
// result.
func (r *scanRun) scan(ctx context.Context, sel selection) result {
	component := sel.component.descriptor.Component
	res := result{resource: scan.FromDescriptor(component.Name, component.Version, sel.resource)}
	logger := r.logger.With(
		slog.String("component", component.Name+":"+component.Version),
		slog.String("resource", sel.resource.ToIdentity().String()))
	if sel.skip != "" {
		res.status, res.reason = statusSkipped, sel.skip
		return res
	}

	logger.Info("scanning resource", slog.String("scanner", r.capabilities.Name))
	report, target, err := r.report(ctx, sel, res.resource)
	res.target = target.Kind
	switch {
	case err == nil:
	case errors.Is(err, scan.ErrSkipped), errors.Is(err, scan.ErrUnsupported), errors.Is(err, errNoSBOM):
		res.status, res.reason = statusSkipped, err.Error()
		logger.Info("resource was skipped", slog.String("reason", res.reason))
		return res
	default:
		return r.failed(logger, res, err)
	}
	res.platforms = scannedPlatforms(report, target)

	observations, uncategorisable, err := triage.Observations(report)
	if err != nil {
		return r.failed(logger, res, fmt.Errorf("scanner %q returned a report that cannot be read: %w", r.capabilities.Name, err))
	}
	for i := range observations {
		observation := &observations[i]
		external := r.policy.ExternalFor(r.capabilities.Name, observation.Assessment)
		assessment, reported, err := r.policy.Assess(res.resource, observation.Finding, r.rescorings, external, r.discoveredAt)
		if err != nil {
			return r.failed(logger, res, err)
		}
		if reported {
			res.findings = append(res.findings, finding{observation: *observation, assessment: assessment})
		}
	}
	res.status = statusSucceeded
	logger.Info("resource was scanned",
		slog.String("target", string(res.target)),
		slog.Int("findings", len(res.findings)),
		// What the scanner found and the triage policy does not report.
		slog.Int("not_reported", len(observations)-len(res.findings)+uncategorisable),
		slog.String("unrated", cmp.Or(report.Details[scan.DetailUnratedVulnerabilities], "0")))
	return res
}

func (r *scanRun) failed(logger *slog.Logger, res result, err error) result {
	res.status, res.reason = statusFailed, err.Error()
	if errors.Is(err, trivy.ErrJavaDBRequired) {
		// What trivy says about it helps nobody: say what to do.
		res.reason = fmt.Sprintf("trivy needs its Java index database to scan this resource: run the command with --%s to download it (about 1 GiB)", FlagJavaDB)
	}
	logger.Error("resource failed to scan", slog.String("reason", res.reason), slog.String("error", err.Error()))
	return res
}

// report has the resource scanned and returns the report with the target the scanner
// was given.
func (r *scanRun) report(ctx context.Context, sel selection, resource scan.Resource) (*scan.Report, scan.Target, error) {
	target, err := scan.Prepare(ctx, r.source(sel.component), sel.resource, r.mode)
	if err != nil {
		return nil, scan.Target{}, err
	}
	if r.capabilities.SBOMOnly() && target.Kind != scan.TargetKindSBOM {
		if target, err = r.inventory(ctx, resource, target); err != nil {
			return nil, scan.Target{}, err
		}
	}
	report, err := r.scanner.Scan(ctx, scan.Request{Resource: resource, Target: target})
	if err != nil {
		return nil, target, err
	}
	return report, target, nil
}

// inventory turns content into the SBOMs a scanner that only reads SBOMs can scan: it
// has the other scanner scan the content and takes the SBOM of every platform from its
// report. The findings of that scan are not used.
//
// The error matches errNoSBOM when the other scanner cannot give an SBOM for every
// platform.
func (r *scanRun) inventory(ctx context.Context, resource scan.Resource, content scan.Target) (scan.Target, error) {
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
	parts := make([]scan.Part, 0, len(report.Results))
	for i := range report.Results {
		result := &report.Results[i]
		mediaType := ""
		if result.SBOM != nil {
			mediaType = result.SBOM.MediaType()
		}
		if mediaType == "" {
			return scan.Target{}, fmt.Errorf("%w: scanner %q returned none%s", errNoSBOM, from.Name, forPlatform(result.Platform))
		}
		parts = append(parts, scan.Part{
			Platform:  result.Platform,
			MediaType: mediaType,
			Content:   direct.NewFromBytes(result.SBOM.Document, direct.WithMediaType(mediaType)),
		})
	}
	// The parts of an sbom target are ordered by platform.
	slices.SortStableFunc(parts, func(a, b scan.Part) int { return cmp.Compare(a.Platform, b.Platform) })
	return scan.Target{Kind: scan.TargetKindSBOM, Parts: parts}, nil
}

func forPlatform(platform string) string {
	if platform == "" {
		return ""
	}
	return " for " + platform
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
