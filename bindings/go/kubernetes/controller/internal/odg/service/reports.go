package service

import (
	"context"
	"errors"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	"ocm.software/open-component-model/bindings/go/triage"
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

// Ingest commits a pushed report as a scan of kind store.ScanKindPush.
//
// The scanner must be one of the configuration: a report that is not partial resolves
// the open findings of its datasource that it does not contain, so a name nobody
// configured must not be able to stand for a datasource. The report has to keep the
// scanner contract, and may only hold finding types the scanner declared when that is
// known. The artifact must be one a resource the principal sees is.
func (s Reports) Ingest(ctx context.Context, p auth.Principal, in IngestInput) (store.CommitScanResult, error) {
	var none store.CommitScanResult
	_, visible, err := s.reading(ctx, p, pushers)
	if err != nil {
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
	var declared []scan.FindingType
	if status.Known() {
		declared = status.Capabilities.FindingTypes
	}
	if err := scanservice.ValidateReport(in.Report, nil, declared); err != nil {
		return none, invalidf("report: %v", err)
	}
	// What the commit will make of the report must work out: a finding without a key
	// is the fault of the report, not of the service.
	if _, _, err := triage.Observations(in.Report); err != nil {
		return none, invalidf("report: %v", err)
	}

	artifact, err := s.store.GetArtifact(ctx, in.Digest)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return none, err
	}
	seen := false
	if err == nil {
		if seen, err = s.artifactVisible(ctx, in.Digest, visible); err != nil {
			return none, err
		}
	}
	if !seen {
		return none, notFoundf("no artifact with digest %q is known: reports are accepted for artifacts of tracked resources", in.Digest)
	}

	result, err := s.store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID:     artifact.ID,
		Scanner:        in.Scanner,
		ScannerVersion: status.Capabilities.Version,
		Kind:           store.ScanKindPush,
		Report:         in.Report,
		FindingTypes:   declared,
		Partial:        in.Partial,
	})
	if errors.Is(err, store.ErrNotFound) {
		return none, notFoundf("no artifact with digest %q is known", in.Digest)
	}
	return result, err
}
