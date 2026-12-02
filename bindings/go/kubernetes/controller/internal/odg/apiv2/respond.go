package apiv2

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// The largest request bodies that are read.
const (
	// maxBody bounds the body of every request but a pushed report.
	maxBody = 4 << 20
	// maxReportBody bounds a pushed scan report, which holds one SBOM per platform.
	maxReportBody = 256 << 20
	// busyRetryAfter is after how many seconds a caller that was told the service is
	// busy asks again.
	busyRetryAfter = 30
)

// internalMessage is all a caller learns about a failure of the service; the log has
// the rest.
const internalMessage = "internal error"

// answer is what a request is answered with: a status and a JSON document.
type answer struct {
	status int
	body   []byte
}

// write sends the answer. The body is JSON whatever it holds, and a client is told not
// to take it for anything else.
func (a answer) write(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Content-Length", strconv.Itoa(len(a.body)))
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// jsonAnswer returns the answer with a value as its document. The value is marshalled
// before anything is written: one that cannot be marshalled is a 500, not half an answer.
func jsonAnswer(status int, v any) answer {
	body, err := plugins.MarshalJSON(v)
	if err != nil {
		slog.Error("an answer of /api/v2 cannot be marshalled", "error", err)
		return answer{
			status: http.StatusInternalServerError,
			body:   []byte(`{"error":{"code":"` + string(odgv2.ErrorCodeInternal) + `","message":"` + internalMessage + `"}}`),
		}
	}
	return answer{status: status, body: body}
}

// writeJSON answers with a JSON document.
func writeJSON(w http.ResponseWriter, status int, v any) {
	jsonAnswer(status, v).write(w)
}

// writeBody answers with a document that is JSON already.
func writeBody(w http.ResponseWriter, status int, body []byte) {
	answer{status: status, body: body}.write(w)
}

// writeError answers with the Error of the contract.
func writeError(w http.ResponseWriter, status int, code odgv2.ErrorCode, message string) {
	jsonAnswer(status, odgv2.Error{Error: odgv2.ErrorDetail{Code: code, Message: message}}).write(w)
}

// invalidf answers 400.
func invalidf(w http.ResponseWriter, format string, args ...any) {
	writeError(w, http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, fmt.Sprintf(format, args...))
}

// fail answers with the error of a service: the status and code of its kind and its text
// when it is an error of the request, and 500 without any detail otherwise.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrInvalidArgument):
		writeError(w, http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, err.Error())
	case errors.Is(err, service.ErrPermissionDenied):
		writeError(w, http.StatusForbidden, odgv2.ErrorCodePermissionDenied, err.Error())
	case errors.Is(err, service.ErrNotFound):
		writeError(w, http.StatusNotFound, odgv2.ErrorCodeNotFound, err.Error())
	case errors.Is(err, service.ErrConflict):
		writeError(w, http.StatusConflict, odgv2.ErrorCodeConflict, err.Error())
	case errors.Is(err, service.ErrRepositoryNotAllowed):
		writeError(w, http.StatusUnprocessableEntity, odgv2.ErrorCodeRepositoryNotAllowed, err.Error())
	default:
		if r.Context().Err() != nil {
			// The caller is gone or the process shuts down: nobody reads the answer.
			slog.InfoContext(r.Context(), "a request of /api/v2 was given up", "route", r.Pattern, "error", err)
		} else {
			slog.ErrorContext(r.Context(), "a request of /api/v2 failed", "route", r.Pattern, "error", err)
		}
		writeError(w, http.StatusInternalServerError, odgv2.ErrorCodeInternal, internalMessage)
	}
}

// badParameter answers a request whose path or query parameters the generated code could
// not read.
func badParameter(w http.ResponseWriter, _ *http.Request, err error) {
	invalidf(w, "%v", err)
}

// decode reads the body of a request to its end and then into v, strictly: a member the
// contract does not know, a duplicate member and anything after the document are errors.
// It answers 400 itself and reports whether the handler goes on.
//
// The body is read whole before anything else happens: only then does the server notice
// a caller that goes away, and cancel the context of the request.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			invalidf(w, "the request body is larger than %d bytes", tooLarge.Limit)
			return false
		}
		invalidf(w, "the request body cannot be read: %v", err)
		return false
	}
	if len(body) == 0 {
		invalidf(w, "a request body is required: a JSON document")
		return false
	}
	if err := json.Unmarshal(body, v, json.RejectUnknownMembers(true)); err != nil {
		invalidf(w, "the request body is not what the contract describes: %v", err)
		return false
	}
	return true
}

// recording remembers how much its reader gave and the error it fails with, whatever a
// decoder makes of either.
type recording struct {
	reader io.Reader
	read   int64
	err    error
}

func (r *recording) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// decodeStream is decode for a large body: the document is decoded while it is read, so
// that the body is not held a second time beside what is decoded from it. A body that is
// decoded was read to its end.
func decodeStream(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	body := &recording{reader: http.MaxBytesReader(w, r.Body, limit)}
	err := json.UnmarshalRead(body, v, json.RejectUnknownMembers(true))
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(body.err, &tooLarge):
		invalidf(w, "the request body is larger than %d bytes", tooLarge.Limit)
	case body.err != nil:
		invalidf(w, "the request body cannot be read: %v", body.err)
	case body.read == 0:
		invalidf(w, "a request body is required: a JSON document")
	default:
		invalidf(w, "the request body is not what the contract describes: %v", err)
	}
	return false
}

// busy answers 429: the service does not take the request now, and the caller asks
// again later.
func busy(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(busyRetryAfter))
	writeError(w, http.StatusTooManyRequests, odgv2.ErrorCodeBusy, message)
}

// paging returns the page a list is asked for. The size is 1 to 500, 50 when absent.
func paging(size *int, token *string) (store.Page, error) {
	page := store.Page{Size: store.DefaultPageSize}
	if size != nil {
		if *size < 1 || *size > store.MaxPageSize {
			return page, fmt.Errorf("page_size must be between 1 and %d", store.MaxPageSize)
		}
		page.Size = *size
	}
	if token != nil {
		page.Token = *token
	}
	return page, nil
}

// deref returns the value a pointer of an optional parameter points to, the zero value
// for an absent one.
func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
