package service

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// The codes of an [Error], one per status the contract defines.
const (
	CodeInvalidArgument = "invalid_argument" // 400
	CodeNotFound        = "not_found"        // 404
	CodeUnsupported     = "unsupported"      // 422
	CodeBusy            = "busy"             // 429
	CodeInternal        = "internal"         // 500
	CodeFetchFailed     = "fetch_failed"     // 502
	CodeNotReady        = "not_ready"        // 503
	CodeTimeout         = "timeout"          // 504
)

const (
	// MaxRequestPartSize is the largest "request" part of a scan upload the handler reads.
	MaxRequestPartSize = 1 << 20
	// RetryAfterSeconds is the Retry-After the handler answers a busy scanner with.
	RetryAfterSeconds = 30

	// maxUploadEpilogue is how much the handler reads of an upload behind its last
	// part: nothing belongs there but the end of the body.
	maxUploadEpilogue = 64 << 10

	partRequest = "request"
	partContent = "content"
)

// HandlerOption configures [NewHandler].
type HandlerOption func(*handler)

// WithRouteMiddleware wraps the handler of every contract route with wrap, which is
// given the route's pattern, for example "POST /v1/scans". The wrapped handler is what
// is registered for the pattern, so it sees the matched request ([http.Request.Pattern]
// is set). GET /v1/openapi.yaml is not a contract route and is not wrapped.
func WithRouteMiddleware(wrap func(pattern string, next http.Handler) http.Handler) HandlerOption {
	return func(h *handler) { h.wrap = wrap }
}

// NewHandler serves the synchronous scanner s over the scanner contract, and the
// contract itself at GET /v1/openapi.yaml.
//
// At most maxConcurrent scans run at once, uploads included; a further request is
// answered 429 without its body being read. The content parts of an upload are streamed
// to files in a directory of their own under tempDir ("" is the system's), which is
// removed when the request ends, however it ends. A content part has no size limit: the
// file system under tempDir is the bound. A scan has given up its place and its files
// before its answer is written, so a caller can send its next scan as soon as it has
// the answer.
//
// s.Capabilities is called for every request and is expected to be cheap. A scan request
// for a target kind or resource type the capabilities exclude is answered 422 before any
// content is read. Scans are not accepted for later: getScan always answers 404.
//
// An error of s that matches [scan.ErrUnsupported] is answered 422, [scan.ErrBusy] 429,
// [scan.ErrNotReady] 503 (as is every error of s.Capabilities), a deadline that
// passed 504 and [scan.ErrFetch] 502; anything else is 500. So is a report of s that
// breaks the contract: it is
// checked with [ValidateReport] against the request and the finding types s declares,
// which is the check a [Client] applies to the answer. Members of a request the handler
// does not know are ignored.
//
// When s implements [scan.ChangeFeed] its changes are served (getChanges), and when it
// implements [scan.AssessmentWriter] and declares [scan.Capabilities.Writeback],
// assessments are written back through it (putAssessments); both are answered 404
// otherwise. A request to write assessments is read whole, at most
// [MaxAssessmentsRequestSize], and takes none of the maxConcurrent places of scans.
func NewHandler(s scan.Scanner, maxConcurrent int, tempDir string, opts ...HandlerOption) http.Handler {
	h := &handler{scanner: s, slots: make(chan struct{}, max(maxConcurrent, 1)), tempDir: tempDir}
	for _, opt := range opts {
		opt(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(Spec)
	})
	return servicev1.HandlerWithOptions(h, servicev1.StdHTTPServerOptions{
		BaseRouter: &router{mux: mux, wrap: h.wrap},
		// Reached when the generated code cannot bind a parameter.
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			errorResponse(http.StatusBadRequest, CodeInvalidArgument, err.Error()).write(w)
		},
	})
}

// router registers the generated routes, each wrapped on its own.
type router struct {
	mux  *http.ServeMux
	wrap func(pattern string, next http.Handler) http.Handler
}

var _ servicev1.ServeMux = (*router)(nil)

func (r *router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	var next http.Handler = http.HandlerFunc(handler)
	if r.wrap != nil {
		next = r.wrap(pattern, next)
	}
	r.mux.Handle(pattern, next)
}

func (r *router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mux.ServeHTTP(w, req)
}

type handler struct {
	scanner scan.Scanner
	slots   chan struct{}
	tempDir string
	wrap    func(pattern string, next http.Handler) http.Handler
}

var _ servicev1.ServerInterface = (*handler)(nil)

func (h *handler) GetCapabilities(w http.ResponseWriter, r *http.Request) {
	capabilities, err := h.scanner.Capabilities(r.Context())
	if err != nil {
		errorResponse(http.StatusServiceUnavailable, CodeNotReady, err.Error()).write(w)
		return
	}
	jsonResponse(http.StatusOK, toWireCapabilities(capabilities, cap(h.slots))).write(w)
}

func (h *handler) GetScan(w http.ResponseWriter, _ *http.Request, id string) {
	errorResponse(http.StatusNotFound, CodeNotFound,
		fmt.Sprintf("unknown scan %q: this scanner answers every scan request with its report", id)).write(w)
}

func (h *handler) GetChanges(w http.ResponseWriter, r *http.Request, params servicev1.GetChangesParams) {
	feed, ok := h.scanner.(scan.ChangeFeed)
	if !ok {
		errorResponse(http.StatusNotFound, CodeNotFound, "the scanner has no change feed").write(w)
		return
	}
	if _, err := h.scanner.Capabilities(r.Context()); err != nil {
		errorResponse(http.StatusServiceUnavailable, CodeNotReady, err.Error()).write(w)
		return
	}
	var cursor string
	if params.Cursor != nil {
		cursor = *params.Cursor
	}
	digests, next, err := feed.Changes(r.Context(), cursor)
	switch {
	case errors.Is(err, scan.ErrUnsupported):
		errorResponse(http.StatusNotFound, CodeNotFound, err.Error()).write(w)
	case err != nil:
		failureResponse(r, err).write(w)
	default:
		// A feed that breaks the contract is noticed where it runs: an empty next cursor
		// would silently start the caller's feed over.
		if err := validateChanges(digests, next); err != nil {
			failureResponse(r, err).write(w)
			return
		}
		if digests == nil {
			digests = []string{}
		}
		jsonResponse(http.StatusOK, servicev1.Changes{Digests: digests, NextCursor: next}).write(w)
	}
}

func (h *handler) PutAssessments(w http.ResponseWriter, r *http.Request) {
	const noWriteback = "the scanner writes no assessments back"
	writer, ok := h.scanner.(scan.AssessmentWriter)
	if !ok {
		errorResponse(http.StatusNotFound, CodeNotFound, noWriteback).write(w)
		return
	}
	capabilities, err := h.scanner.Capabilities(r.Context())
	if err != nil {
		errorResponse(http.StatusServiceUnavailable, CodeNotReady, err.Error()).write(w)
		return
	}
	if !capabilities.Writeback {
		errorResponse(http.StatusNotFound, CodeNotFound, noWriteback).write(w)
		return
	}
	// The body is read to its end before anything is written to the source: only then
	// is the context of the request cancelled when the caller goes away.
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxAssessmentsRequestSize+1))
	switch {
	case err != nil:
		errorResponse(http.StatusBadRequest, CodeInvalidArgument, fmt.Sprintf("read the request: %v", err)).write(w)
		return
	case len(body) > MaxAssessmentsRequestSize:
		errorResponse(http.StatusBadRequest, CodeInvalidArgument,
			fmt.Sprintf("the request is larger than %d bytes", MaxAssessmentsRequestSize)).write(w)
		return
	}
	var request servicev1.AssessmentsRequest
	if err := json.Unmarshal(body, &request); err != nil {
		errorResponse(http.StatusBadRequest, CodeInvalidArgument, err.Error()).write(w)
		return
	}
	resource, decisions, err := fromWireAssessments(&request)
	if err != nil {
		errorResponse(http.StatusBadRequest, CodeInvalidArgument, err.Error()).write(w)
		return
	}
	results, err := writer.WriteAssessments(r.Context(), resource, decisions)
	if err != nil {
		failureResponse(r, err).write(w)
		return
	}
	// The check the caller applies to the answer: results it would refuse are a failure
	// of this scanner, noticed where the scanner runs.
	if err := validateAssessmentResults(results, len(decisions)); err != nil {
		failureResponse(r, fmt.Errorf("the scanner returned invalid results: %w", err)).write(w)
		return
	}
	jsonResponse(http.StatusOK, toWireAssessmentResults(results)).write(w)
}

func (h *handler) CreateScan(w http.ResponseWriter, r *http.Request) {
	// The answer is written after the scan has given up its slot and its files: a caller
	// that has its answer can send the next scan at once and must not find the scanner
	// still busy with the last one.
	h.createScan(r).write(w)
}

func (h *handler) createScan(r *http.Request) response {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return busyResponse("the scanner runs its maximum of " + strconv.Itoa(cap(h.slots)) + " scans")
	}
	ctx := r.Context()

	capabilities, err := h.scanner.Capabilities(ctx)
	if err != nil {
		return errorResponse(http.StatusServiceUnavailable, CodeNotReady, err.Error())
	}

	parts, err := r.MultipartReader()
	if err != nil {
		return errorResponse(http.StatusBadRequest, CodeInvalidArgument, err.Error())
	}
	wireRequest, err := readRequestPart(parts)
	if err != nil {
		return errorResponse(http.StatusBadRequest, CodeInvalidArgument, err.Error())
	}
	request := scan.Request{
		Resource: fromWireResource(wireRequest.Resource),
		Target:   scan.Target{Kind: scan.TargetKind(wireRequest.Target.Kind)},
	}
	switch {
	case !capabilities.AcceptsTarget(request.Target.Kind):
		return errorResponse(http.StatusUnprocessableEntity, CodeUnsupported,
			fmt.Sprintf("the scanner does not accept targets of kind %q", request.Target.Kind))
	case !capabilities.AcceptsResourceType(request.Resource.Type):
		return errorResponse(http.StatusUnprocessableEntity, CodeUnsupported,
			fmt.Sprintf("the scanner does not scan resources of type %q", request.Resource.Type))
	}

	dir, err := os.MkdirTemp(h.tempDir, "scan-")
	if err != nil {
		return failureResponse(r, fmt.Errorf("create upload directory: %w", err))
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.WarnContext(ctx, "scan upload directory was not removed", "path", dir, "error", err)
		}
	}()

	for i, part := range wireRequest.Target.Parts {
		if request.Target.Kind == scan.TargetKindReference {
			// Nothing is uploaded for the part: the scanner fetches its content itself.
			reference, err := fromWireReference(part)
			if err != nil {
				return errorResponse(http.StatusBadRequest, CodeInvalidArgument, fmt.Sprintf("target part %d: %v", i, err))
			}
			request.Target.Parts = append(request.Target.Parts, scan.Part{
				Platform:  part.Platform,
				MediaType: part.MediaType,
				Reference: reference,
			})
			continue
		}
		if part.Reference != nil {
			return errorResponse(http.StatusBadRequest, CodeInvalidArgument,
				fmt.Sprintf("target part %d of a target of kind %q names a reference", i, request.Target.Kind))
		}
		content, status, err := receiveContentPart(parts, dir, i, len(wireRequest.Target.Parts))
		if err != nil {
			if status == http.StatusBadRequest {
				return errorResponse(status, CodeInvalidArgument, err.Error())
			}
			return failureResponse(r, err)
		}
		if part.MediaType != "" {
			content.SetMediaType(part.MediaType)
		}
		request.Target.Parts = append(request.Target.Parts, scan.Part{
			Platform:  part.Platform,
			MediaType: part.MediaType,
			Content:   content,
		})
	}
	if extra, err := parts.NextPart(); !errors.Is(err, io.EOF) {
		message := "the upload does not end after its content parts"
		if err == nil {
			message = fmt.Sprintf("unexpected part %q: the target has %d parts", extra.FormName(), len(wireRequest.Target.Parts))
		}
		return errorResponse(http.StatusBadRequest, CodeInvalidArgument, message)
	}
	// The upload is read to the end of the request body, not just to its closing
	// boundary: only then does the server watch the connection, and only then is the
	// context of the request cancelled when the caller goes away. Without it a scan
	// would run on for a caller that has given up whenever the end of the body arrives
	// a moment behind the last part.
	switch rest, err := io.Copy(io.Discard, io.LimitReader(r.Body, maxUploadEpilogue+1)); {
	case err != nil:
		return errorResponse(http.StatusBadRequest, CodeInvalidArgument, fmt.Sprintf("read the end of the upload: %v", err))
	case rest > maxUploadEpilogue:
		return errorResponse(http.StatusBadRequest, CodeInvalidArgument, "the upload does not end after its content parts")
	}

	report, err := h.scanner.Scan(ctx, request)
	if err != nil {
		return failureResponse(r, err)
	}
	// The check the caller applies to the answer: a report it would refuse is a failure
	// of this scanner, noticed where the scanner runs.
	if err := ValidateReport(report, &request.Target, capabilities.FindingTypes); err != nil {
		return failureResponse(r, fmt.Errorf("the scanner returned an invalid report: %w", err))
	}
	wireReport, err := toWireReport(report)
	if err != nil {
		return failureResponse(r, fmt.Errorf("the scanner returned an invalid report: %w", err))
	}
	return jsonResponse(http.StatusOK, wireReport)
}

// readRequestPart reads the first part of a scan upload and checks everything about it
// the generated code does not: its size, required members and enums. Members it does
// not know are ignored, as the contract asks of every scanner: a caller of a later
// version of the contract may send more.
func readRequestPart(parts *multipart.Reader) (*servicev1.ScanRequest, error) {
	part, err := parts.NextPart()
	if err != nil {
		return nil, fmt.Errorf("read the first part: %w", err)
	}
	if part.FormName() != partRequest {
		return nil, fmt.Errorf("the first part must be %q, got %q", partRequest, part.FormName())
	}
	data, err := io.ReadAll(io.LimitReader(part, MaxRequestPartSize+1))
	if err != nil {
		return nil, fmt.Errorf("read part %q: %w", partRequest, err)
	}
	if len(data) > MaxRequestPartSize {
		return nil, fmt.Errorf("part %q is larger than %d bytes", partRequest, MaxRequestPartSize)
	}
	var request servicev1.ScanRequest
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, fmt.Errorf("part %q: %w", partRequest, err)
	}
	if err := validateResource(request.Resource.Name, request.Resource.Type, string(request.Resource.Kind)); err != nil {
		return nil, err
	}
	if err := validateTarget(scan.TargetKind(request.Target.Kind), len(request.Target.Parts)); err != nil {
		return nil, err
	}
	return &request, nil
}

// receiveContentPart streams content part index of an upload into a file in dir. The
// status tells a broken upload (400) from a failure to store it (500).
func receiveContentPart(parts *multipart.Reader, dir string, index, total int) (*filesystem.Blob, int, error) {
	part, err := parts.NextPart()
	if errors.Is(err, io.EOF) {
		return nil, http.StatusBadRequest, fmt.Errorf("the target has %d parts, the upload has %d content parts", total, index)
	}
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read content part %d: %w", index, err)
	}
	if part.FormName() != partContent {
		return nil, http.StatusBadRequest, fmt.Errorf("part %d after %q must be %q, got %q", index, partRequest, partContent, part.FormName())
	}
	file, err := os.CreateTemp(dir, "part-")
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("store content part %d: %w", index, err)
	}
	_, err = blob.CopyReader(file, readerError{part})
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	var broken uploadError
	if errors.As(err, &broken) {
		return nil, http.StatusBadRequest, fmt.Errorf("read content part %d: %w", index, broken.error)
	}
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("store content part %d: %w", index, err)
	}
	content, err := filesystem.GetBlobFromOSPath(file.Name())
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("store content part %d: %w", index, err)
	}
	return content, 0, nil
}

// uploadError marks an error that came from reading the upload, not from storing it.
type uploadError struct{ error }

// readerError marks the errors of a reader as upload errors.
type readerError struct{ io.Reader }

func (r readerError) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = uploadError{err}
	}
	return n, err
}

// response is a complete answer, marshalled before any of it is written: a value that
// cannot be marshalled becomes an error instead of a truncated success.
type response struct {
	status     int
	body       []byte
	retryAfter bool
}

func (r response) write(w http.ResponseWriter) {
	if r.retryAfter {
		w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(r.body)))
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

func jsonResponse(status int, v any) response {
	body, err := plugins.MarshalJSON(v)
	if err != nil {
		return response{
			status: http.StatusInternalServerError,
			body:   []byte(`{"error":{"code":"` + CodeInternal + `","message":"the response could not be encoded"}}`),
		}
	}
	return response{status: status, body: body}
}

func errorResponse(status int, code, message string) response {
	return jsonResponse(status, servicev1.Error{Error: servicev1.ErrorDetail{Code: code, Message: message}})
}

func busyResponse(message string) response {
	busy := errorResponse(http.StatusTooManyRequests, CodeBusy, message)
	busy.retryAfter = true
	return busy
}

// failureResponse is the answer to a request whose scanner call failed.
func failureResponse(r *http.Request, err error) response {
	var tool *scan.ToolError
	switch {
	case errors.Is(err, scan.ErrUnsupported):
		return errorResponse(http.StatusUnprocessableEntity, CodeUnsupported, err.Error())
	case errors.Is(err, scan.ErrBusy):
		return busyResponse(err.Error())
	case errors.Is(err, scan.ErrNotReady):
		// The scanner was ready when the request came in and is not any more.
		return errorResponse(http.StatusServiceUnavailable, CodeNotReady, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return errorResponse(http.StatusGatewayTimeout, CodeTimeout, err.Error())
	case errors.Is(err, scan.ErrFetch):
		// The content of a reference target could not be fetched: nothing was scanned.
		slog.WarnContext(r.Context(), "the content of a scan could not be fetched", "pattern", r.Pattern, "error", err)
		return errorResponse(http.StatusBadGateway, CodeFetchFailed, err.Error())
	default:
		if r.Context().Err() != nil {
			// Nobody reads the answer: the caller went away, and with it the request's context.
			slog.InfoContext(r.Context(), "scanner request ended by its caller", "pattern", r.Pattern, "error", err)
		} else {
			slog.ErrorContext(r.Context(), "scanner request failed", "pattern", r.Pattern, "error", err)
		}
		message := err.Error()
		// What the tool wrote says what went wrong; the exit status around it does not.
		if errors.As(err, &tool) && tool.Stderr != "" {
			message = tool.Stderr
		}
		return errorResponse(http.StatusInternalServerError, CodeInternal, message)
	}
}
