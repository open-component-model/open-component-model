package apiv2

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// MaxConcurrentExports is how many exports the API builds and writes at a time. An
// export is held in memory as a whole while it is built and encoded (the libraries of
// the formats write a document in one piece); further ones are answered 429 until one is
// done.
const MaxConcurrentExports = 2

// HeaderOmittedFindings says how many findings an export could not carry in its format
// (ODG-Omitted-Findings in the contract; header names do not tell upper from lower case).
const HeaderOmittedFindings = "Odg-Omitted-Findings"

// startedAnswer sends the status of an answer with the first byte of its body, so that
// a document that cannot be written at all is still answered as an error.
type startedAnswer struct {
	w       http.ResponseWriter
	started bool
}

func (s *startedAnswer) Write(p []byte) (int, error) {
	if !s.started {
		s.started = true
		s.w.WriteHeader(http.StatusOK)
	}
	return s.w.Write(p)
}

// ExportScanPolicy serves exportScanPolicy. The document is built before anything is
// answered, and written to the connection by the library of its format without another
// copy in between.
func (a *API) ExportScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID, params odgv2.ExportScanPolicyParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	if !params.Format.Valid() {
		invalidf(w, "format %q is not one of cyclonedx, openvex and sarif", params.Format)
		return
	}
	select {
	case a.exports <- struct{}{}:
		defer func() { <-a.exports }()
	default:
		busy(w, fmt.Sprintf("%d exports are being written, which is as many as the service writes at a time; ask again later", MaxConcurrentExports))
		return
	}
	export, err := a.services.Exchange.Export(r.Context(), principal, service.ExportInput{
		PolicyID: id, ResourceID: params.ResourceID, Format: service.ExportFormat(params.Format),
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	header := w.Header()
	header.Set("Content-Type", export.MediaType)
	header.Set("Content-Disposition", `attachment; filename="`+export.Filename+`"`)
	header.Set(HeaderOmittedFindings, strconv.Itoa(export.Omitted))
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	answer := &startedAnswer{w: w}
	if err := export.Write(answer); err != nil {
		if !answer.started {
			for _, name := range []string{"Content-Disposition", HeaderOmittedFindings, "Cache-Control"} {
				header.Del(name)
			}
			fail(w, r, fmt.Errorf("writing the export of scan policy %q: %w", id, err))
			return
		}
		// The status is sent: the answer ends short, which is all that can tell the
		// client that it is not the document.
		slog.ErrorContext(r.Context(), "an export could not be written to its end", "policy", id, "format", string(params.Format), "error", err.Error())
	}
}

// The largest documents of standard formats that are read. The libraries that read the
// formats take a document as a whole, so it is held in memory beside what is read from
// it.
const (
	// maxVEXBody bounds a VEX document that is imported.
	maxVEXBody = 16 << 20
	// maxSARIFBody bounds a SARIF log that is pushed.
	maxSARIFBody = 64 << 20
)

// readDocument reads the body of a request to its end, as a document of a standard
// format, with the reader of the library that knows the format. It answers 400 itself,
// with what the library says is wrong, and reports whether the handler goes on.
func readDocument[T any](w http.ResponseWriter, r *http.Request, limit int64, read func(io.Reader) (*T, error)) (*T, bool) {
	document, err := read(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return document, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		invalidf(w, "the request body is larger than %d bytes", tooLarge.Limit)
		return nil, false
	}
	invalidf(w, "the request body is not what the operation takes: %v", err)
	return nil, false
}

// ImportVEX serves importVEX.
func (a *API) ImportVEX(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID, params odgv2.ImportVEXParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var scope triage.Scope
	if params.Scope != nil {
		if !params.Scope.Valid() {
			invalidf(w, "scope %q is not one of global, component, artefact and single", *params.Scope)
			return
		}
		scope = triage.Scope(*params.Scope)
	}
	document, ok := readDocument(w, r, maxVEXBody, vex.Read)
	if !ok {
		return
	}
	imported, err := a.services.Exchange.ImportVEX(r.Context(), principal, service.VEXImportInput{
		PolicyID: id, ResourceID: params.ResourceID, Scope: scope, Document: document,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.VEXImportResult{
		PolicyID:   imported.PolicyID,
		Tenant:     imported.Tenant,
		Scope:      odgv2.RescoringScope(imported.Scope),
		DocumentID: imported.DocumentID,
		Created:    imported.Created,
		Existing:   imported.Existing,
		Statements: make([]odgv2.VEXStatementResult, len(imported.Statements)),
	}
	for i := range imported.Statements {
		statement := &imported.Statements[i]
		rescorings := make([]odgv2.VEXRescoring, len(statement.Rescorings))
		for j, rescoring := range statement.Rescorings {
			rescorings[j] = odgv2.VEXRescoring{ID: rescoring.ID, Created: rescoring.Created, ResourceIds: list(rescoring.ResourceIDs)}
		}
		answer.Statements[i] = odgv2.VEXStatementResult{
			Index:         statement.Index,
			Vulnerability: statement.Vulnerability,
			Status:        string(statement.Status),
			Outcome:       odgv2.VEXOutcome(statement.Outcome),
			Reason:        statement.Reason,
			Rescorings:    rescorings,
		}
	}
	writeJSON(w, http.StatusOK, answer)
}

// IngestSARIF serves ingestSARIF. Like a pushed report, the log is held in memory until
// its findings are committed: who may not push is refused before anything is read, and
// logs and reports together are taken MaxConcurrentReports at a time.
func (a *API) IngestSARIF(w http.ResponseWriter, r *http.Request, params odgv2.IngestSARIFParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	if err := a.services.Reports.MayIngest(principal); err != nil {
		fail(w, r, err)
		return
	}
	switch {
	case params.Scanner == "":
		invalidf(w, "scanner is required")
		return
	case params.Digest == "":
		invalidf(w, "digest is required")
		return
	}
	select {
	case a.reports <- struct{}{}:
		defer func() { <-a.reports }()
	default:
		busy(w, fmt.Sprintf("%d scan reports are being committed, which is as many as the service takes at a time; push again later",
			MaxConcurrentReports))
		return
	}
	log, ok := readDocument(w, r, maxSARIFBody, sarif.Read)
	if !ok {
		return
	}
	_, err := a.services.Reports.IngestSARIF(r.Context(), principal, service.SARIFInput{
		Scanner: params.Scanner, Digest: params.Digest, Partial: deref(params.Partial), Log: log,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
