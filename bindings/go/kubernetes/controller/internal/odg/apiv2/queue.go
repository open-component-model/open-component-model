package apiv2

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
)

// ListScanTasks serves listScanTasks.
func (a *API) ListScanTasks(w http.ResponseWriter, r *http.Request, params odgv2.ListScanTasksParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	filter := service.TaskFilter{Scanner: deref(params.Scanner), Digest: deref(params.Digest)}
	if kind := deref(params.Kind); kind != "" {
		if !kind.Valid() {
			invalidf(w, "kind %q is not one of resolve, content and match", kind)
			return
		}
		filter.Kind = store.TaskKind(kind)
	}
	for _, state := range deref(params.State) {
		if !state.Valid() {
			invalidf(w, "state %q is not one of pending, running, waiting and failed", state)
			return
		}
		filter.States = append(filter.States, store.TaskState(state))
	}
	tasks, next, err := a.services.Scans.ListTasks(r.Context(), principal, filter, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.ScanTaskList{Tasks: toTasks(tasks), NextPageToken: next})
}

// GetScanTask serves getScanTask.
func (a *API) GetScanTask(w http.ResponseWriter, r *http.Request, id odgv2.ScanTaskID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	task, err := a.services.Scans.GetTask(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.ScanTaskResult{Task: toTask(task)})
}

// priority reads a priority of the contract.
func priority(name odgv2.Priority) (store.Priority, bool) {
	if !name.Valid() {
		return 0, false
	}
	parsed, err := store.ParsePriority(string(name))
	return parsed, err == nil
}

// TriggerScans serves triggerScans.
func (a *API) TriggerScans(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.TriggerScansRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	in := service.TriggerInput{
		Selectors: fromSelectors(body.Resources), ResourceIDs: body.ResourceIds, Scanners: body.Scanners, Content: body.Content,
	}
	if body.Priority != "" {
		if in.Priority, ok = priority(body.Priority); !ok {
			invalidf(w, "priority %q is not one of low, medium, high and critical", body.Priority)
			return
		}
	}
	if body.Mode != "" {
		if !body.Mode.Valid() {
			invalidf(w, "mode %q is not one of binary, sbom and sbom_with_binary_fallback", body.Mode)
			return
		}
		in.Mode = scan.Mode(body.Mode)
	}
	tasks, err := a.services.Scans.Trigger(r.Context(), principal, in)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, odgv2.ScanTaskBatch{Tasks: toTasks(tasks)})
}

// UpdateScanTask serves updateScanTask.
func (a *API) UpdateScanTask(w http.ResponseWriter, r *http.Request, id odgv2.ScanTaskID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.UpdateScanTaskRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	wanted, ok := priority(body.Priority)
	if !ok {
		invalidf(w, "priority is required: one of low, medium, high and critical")
		return
	}
	task, err := a.services.Scans.UpdatePriority(r.Context(), principal, id, wanted)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.ScanTaskResult{Task: toTask(task)})
}

// RetryScanTask serves retryScanTask.
func (a *API) RetryScanTask(w http.ResponseWriter, r *http.Request, id odgv2.ScanTaskID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	task, err := a.services.Scans.Retry(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.ScanTaskResult{Task: toTask(task)})
}

// DeleteScanTask serves deleteScanTask.
func (a *API) DeleteScanTask(w http.ResponseWriter, r *http.Request, id odgv2.ScanTaskID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	if err := a.services.Scans.DeleteTask(r.Context(), principal, id); err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListScans serves listScans.
func (a *API) ListScans(w http.ResponseWriter, r *http.Request, params odgv2.ListScansParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	scans, next, err := a.services.Scans.List(r.Context(), principal, service.ScanFilter{
		Digest: deref(params.Digest), Scanner: deref(params.Scanner), From: deref(params.From), To: deref(params.To),
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ScanList{Scans: make([]odgv2.Scan, len(scans)), NextPageToken: next}
	for i := range scans {
		answer.Scans[i] = toScan(&scans[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// GetScanEvidence serves getScanEvidence. The document is written as it is read from
// the store and is not held as a whole.
func (a *API) GetScanEvidence(w http.ResponseWriter, r *http.Request, id odgv2.ScanID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	evidence, err := a.services.Scans.Evidence(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	sum, err := hex.DecodeString(strings.TrimPrefix(evidence.Digest, "sha256:"))
	if err != nil {
		fail(w, r, fmt.Errorf("the digest %q of the evidence of scan %d: %w", evidence.Digest, id, err))
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Content-Length", strconv.FormatInt(evidence.Size, 10))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Repr-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(sum)+":")
	header.Set("ETag", `"`+evidence.Digest+`"`)
	w.WriteHeader(http.StatusOK)
	if err := a.services.Scans.WriteEvidence(r.Context(), evidence, w); err != nil {
		// The status is sent. The answer ends short of the length it announced, which
		// is what tells the client that it is not the document.
		slog.ErrorContext(r.Context(), "the evidence of a scan could not be written", "scan", id, "digest", evidence.Digest, "error", err.Error())
	}
}

// IngestScanReport serves ingestScanReport.
//
// A report may be as large as maxReportBody and is held in memory until it is committed.
// Who may not push at all is refused before anything is read, and no more than
// MaxConcurrentReports reports are taken at a time: a further one is answered 429. The
// body is decoded while it is read, to its end, before the report is checked and
// committed.
func (a *API) IngestScanReport(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	if err := a.services.Reports.MayIngest(principal); err != nil {
		fail(w, r, err)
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
	var body odgv2.IngestScanReportRequest
	if !decodeStream(w, r, maxReportBody, &body) {
		return
	}
	report, err := scanservice.ReportFromWire(&body.Report)
	if err != nil {
		invalidf(w, "report: %v", err)
		return
	}
	_, err = a.services.Reports.Ingest(r.Context(), principal, service.IngestInput{
		Scanner: body.Scanner, Digest: body.Digest, Partial: deref(body.Partial), Report: report,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// ListScanners serves listScanners: the scanners the service asks, then those that only
// push.
func (a *API) ListScanners(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	scanners, err := a.services.Scanners.List(r.Context(), principal)
	if err != nil {
		fail(w, r, err)
		return
	}
	pushOnly, err := a.services.Scanners.PushOnly(r.Context(), principal)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ScannerList{Scanners: make([]odgv2.Scanner, 0, len(scanners)+len(pushOnly))}
	for i := range scanners {
		answer.Scanners = append(answer.Scanners, toScanner(&scanners[i]))
	}
	for _, scanner := range pushOnly {
		// Nothing is asked of it: there is a name, what the service has findings of
		// from it, and nothing that could be wrong.
		answer.Scanners = append(answer.Scanners, odgv2.Scanner{
			Name: scanner.Name, PushOnly: true, Healthy: true, FindingTypes: texts[string](scanner.FindingTypes),
		})
	}
	writeJSON(w, http.StatusOK, answer)
}
