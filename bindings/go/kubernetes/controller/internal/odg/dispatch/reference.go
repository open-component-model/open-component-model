package dispatch

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The details of a scan that say how its content got to the scanner. They are part of
// the scans of scanners the configuration has fetch content themselves
// (scan.config.ocm.software, fetch: reference), and of no other scan.
const (
	// DetailFetch is telemetry.FetchReference when the scanner was told where the
	// content is and fetched it itself, telemetry.FetchContent when it was handed the
	// content.
	DetailFetch = "fetch"
	// DetailFetchFallback says why the content was handed over although the scanner is
	// configured to fetch: the reason, and what was found.
	DetailFetchFallback = "fetch_fallback"
)

// reasonError is the reason content is handed over when it could not be found out
// whether a reference can be given: the download then says what is wrong.
const reasonError = telemetry.ReasonError

// reasonNotKept stands for the reason content was handed over in the details of a
// scan whose scanner accepted it for later (the answer 202): the reason was decided,
// counted and logged when the scan was requested, and a task that waits for its
// scanner keeps the id of the scan and nothing else.
const (
	reasonNotKept = "not_kept"
	detailNotKept = "the scanner accepted the scan for later; why its content was handed over was counted and logged when the scan was requested"
)

// fetched says how the content of a scan gets to its scanner, for a scanner the
// configuration has fetch content itself.
type fetched struct {
	// reference reports that the scanner is told where the content is.
	reference bool
	// reason is why it is not: telemetry.ReasonScanner, one of the reasons of
	// ocmaccess, or reasonError. telemetry.ReasonEligible with a reference.
	reason string
	// detail says what was found, empty with a reference.
	detail string
}

// details returns the details of the scan that say how its content got to the scanner.
func (f *fetched) details() map[string]string {
	if f.reference {
		return map[string]string{DetailFetch: telemetry.FetchReference}
	}
	return map[string]string{DetailFetch: telemetry.FetchContent, DetailFetchFallback: f.reason + ": " + f.detail}
}

// referring is the scan source of a task whose scanner is configured to fetch content
// itself: where scan.Prepare would download the content it is asked for a reference
// first, and says whether one can be given.
//
// A reference is given when all of this holds, and the content is downloaded and
// handed over otherwise, as for every other scanner:
//
//   - the scanner declares that it fetches (it lists the target kind reference);
//   - the content is kept at a place a scanner can fetch it from by digest, that digest
//     is the digest of the artifact the task is about, the tenant of the usage may read
//     that place, and what the scanner authenticates with there is nothing, or a token
//     that is short-lived and limited to pulling that repository
//     (ocmaccess.Client.Reference decides all of that, and never hands out a login).
//
// What was decided, and why, is kept on the run: it goes into the details of the scan
// and is counted.
type referring struct {
	*spool
	run  *run
	ocm  *ocmaccess.Client
	desc *descriptor.Descriptor
	// repository is the repository specification of the usage the content is read
	// through.
	repository []byte
}

var _ scan.ReferenceSource = (*referring)(nil)

// Reference returns the part of a reference target for the content of a resource, and
// false when the content has to be handed over. It never fails: when it cannot be
// found out whether a reference can be given, the content is handed over, and the
// download says what is wrong.
func (s *referring) Reference(ctx context.Context, res *descriptor.Resource) (scan.Part, bool, error) {
	r := s.run
	if !r.capabilities.FetchesByReference() {
		r.fetch = &fetched{reason: telemetry.ReasonScanner, detail: "the scanner does not declare that it fetches content"}
		return scan.Part{}, false, nil
	}
	part, err := s.ocm.Reference(ctx, s.repository, s.desc, res, r.task.Digest)
	var refused *ocmaccess.NoReferenceError
	switch {
	case errors.As(err, &refused):
		detail := refused.Detail
		if refused.Err != nil {
			detail += ": " + refused.Err.Error()
		}
		r.fetch = &fetched{reason: refused.Reason, detail: detail}
		return scan.Part{}, false, nil
	case err != nil:
		r.fetch = &fetched{reason: reasonError, detail: err.Error()}
		return scan.Part{}, false, nil
	}
	r.fetch = &fetched{reference: true, reason: telemetry.ReasonEligible}
	return part, true, nil
}

// fetchOfReport returns how the content of a scan got to its scanner as the report of
// a scan says it that the scanner accepted for later, for a scanner the configuration
// has fetch content itself: a report on a reference target answers a request that
// named a reference, a report on content one that carried the content. It is nil for a
// scanner that is not configured to fetch and for a report on SBOMs, which are never
// fetched: the scans of such requests say nothing about fetching.
func fetchOfReport(scanner scanners.Scanner, target scan.TargetKind) *fetched {
	switch {
	case !scanner.FetchByReference:
		return nil
	case target == scan.TargetKindReference:
		return &fetched{reference: true, reason: telemetry.ReasonEligible}
	case target == scan.TargetKindOCILayout, target == scan.TargetKindArchive, target == scan.TargetKindFile:
		return &fetched{reason: reasonNotKept, detail: detailNotKept}
	default:
		return nil
	}
}

// fetchDetails returns what the details of the scan of a run say about how its content
// got to the scanner as a JSON object, nil when they say nothing.
func fetchDetails(r *run) jsontext.Value {
	if r.fetch == nil {
		return nil
	}
	data, err := json.Marshal(r.fetch.details(), ocmruntime.JSONOptions)
	if err != nil {
		return nil
	}
	return data
}

// decided counts and logs how the content of the scan of a run gets to its scanner,
// once the request is built. A run whose scanner is not configured to fetch decides
// nothing.
func (d *Dispatcher) decided(r *run) {
	if r.fetch == nil {
		return
	}
	d.metrics.fetched(r.ctx, r.task.Scanner, r.fetch)
	if r.fetch.reference {
		slog.DebugContext(r.ctx, "the scanner fetches the content itself", "task", r.task.ID, "scanner", r.task.Scanner, "digest", r.task.Digest)
		return
	}
	slog.InfoContext(r.ctx, "the scanner is configured to fetch content and is handed it instead", "task", r.task.ID,
		"scanner", r.task.Scanner, "digest", r.task.Digest, "reason", r.fetch.reason, "detail", r.fetch.detail)
}
