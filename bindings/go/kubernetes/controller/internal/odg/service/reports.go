package service

import (
	"context"
	"errors"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
)

// Reports takes the scan reports scanners push without being asked.
type Reports struct{ *core }

// IngestInput is a pushed scan report.
type IngestInput struct {
	// Scanner is the name of a configured scanner; it is the datasource of the findings.
	Scanner string
	// Digest is the digest of the artifact the report is about.
	Digest string
	// Partial says that the report holds only some of the findings of the artifact:
	// findings it does not contain are left as they are.
	Partial bool
	// Report is the report in the form of the scanner contract, already read from the
	// wire (scan/service.ReportFromWire).
	Report *scan.Report
}

// MayIngest says whether the principal may push scan reports at all, before anything of
// a report is read.
//
// Findings, SBOMs and what a source says about findings belong to the artifact, which
// every tenant that uses it shares: a report changes what all of them see. It is
// therefore accepted only from a principal whose binding of a role that permits pushing
// covers every tenant.
func (s Reports) MayIngest(p auth.Principal) error {
	scope, err := scopeOf(p, pushers)
	if err != nil {
		return err
	}
	if !scope.All() {
		return deniedf("a pushed report changes what every tenant that uses the artifact sees: " +
			"it needs a role scanner or admin that is bound to every tenant (the pattern .*)")
	}
	return nil
}

// Ingest commits a pushed report as a scan of kind store.ScanKindPush, for a principal
// that may push (MayIngest). The history names the principal as the one who pushed it.
//
// The scanner must be one of the configuration: a report that is not partial resolves
// the open findings of its datasource that it does not contain, so a name nobody
// configured must not be able to stand for a datasource. The report has to keep the
// scanner contract, and may only hold finding types the scanner declared when that is
// known: what the scanner answered this process, and while it has not answered it
// (the process started while the scanner was down), what is kept as its declaration
// for all processes of the service. The artifact must be known. A report with a
// finding the store cannot keep is refused as a whole. The report is kept as the
// evidence of the scan, like the report of a scan the service asked for.
func (s Reports) Ingest(ctx context.Context, p auth.Principal, in IngestInput) (store.CommitScanResult, error) {
	var none store.CommitScanResult
	if err := s.MayIngest(p); err != nil {
		return none, err
	}
	switch {
	case in.Scanner == "":
		return none, invalidf("scanner is required")
	case in.Digest == "":
		return none, invalidf("digest is required")
	case in.Report == nil:
		return none, invalidf("report is required")
	}
	status, ok := s.scanners.Status(in.Scanner)
	if !ok {
		return none, invalidf("scanner %q is not configured: reports are accepted for the scanners of scan.config.ocm.software only", in.Scanner)
	}
	if !status.Known() {
		// The scanner has not answered this process: what it declared to another one,
		// or to an earlier one, is what its reports are held to.
		if _, err := s.scanners.Recall(ctx); err != nil {
			return none, err
		}
		status, _ = s.scanners.Status(in.Scanner)
	}
	declared := status.Capabilities.FindingTypes
	if err := scanservice.ValidateReport(in.Report, nil, declared); err != nil {
		return none, invalidf("report: %v", err)
	}

	artifact, err := s.store.GetArtifact(ctx, in.Digest)
	if errors.Is(err, store.ErrNotFound) {
		return none, notFoundf("no artifact with digest %q is known: reports are accepted for artifacts of tracked resources", in.Digest)
	}
	if err != nil {
		return none, err
	}

	result, err := s.store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID:     artifact.ID,
		Scanner:        in.Scanner,
		ScannerVersion: status.Capabilities.Version,
		Kind:           store.ScanKindPush,
		Report:         in.Report,
		FindingTypes:   declared,
		Partial:        in.Partial,
		Actor:          p.Actor(),
		Evidence:       store.ReportEvidence(in.Report),
	})
	// A report the store refuses for its content is the mistake of whoever pushed it.
	var refused *store.ReportError
	switch {
	case errors.As(err, &refused):
		return none, invalidf("report: %v", refused.Err)
	case errors.Is(err, store.ErrNotFound):
		return none, notFoundf("no artifact with digest %q is known", in.Digest)
	}
	return result, err
}
