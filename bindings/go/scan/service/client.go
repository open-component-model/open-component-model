package service

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// MaxAnswerSize is the largest report (or other successful answer) a [Client] reads from
// a scanner service. A report holds one SBOM per platform; a larger answer is refused
// with an error rather than held in memory.
const MaxAnswerSize = 1 << 30

// maxErrorBody is how much of an error response the client reads.
const maxErrorBody = 64 << 10

var (
	// ErrNoAnswer is matched by the error of a request to a scanner service that got no
	// complete HTTP answer: the connection was refused or reset, the name did not resolve,
	// the TLS handshake failed, or writing the request or reading the answer broke off.
	// Repeating the unchanged request later is safe.
	//
	// It is not matched when the caller's context ended (the error then matches the
	// context's), when the content of the request could not be read ([ErrContent]), by an
	// [*Error] (the scanner did answer), or by a complete answer that breaks the contract.
	//
	// A timeout of the [http.Client] itself matches both ErrNoAnswer and
	// [context.DeadlineExceeded]: check ErrNoAnswer first.
	ErrNoAnswer = errors.New("no answer from the scanner")

	// ErrContent is matched by the error of [Client.Scan] when the content of a target
	// part could not be read. It is a failure of the source of the content, not of the
	// scanner, and the cause stays in the chain.
	ErrContent = errors.New("content of the scan target cannot be read")
)

// Error is an answer of a scanner service that is neither a report nor an accepted scan.
type Error struct {
	// Status is the HTTP status of the answer.
	Status int
	// Code is the error code of the contract, one of the Code constants. It is "" when the
	// answer did not have the contract's error shape, for example when a proxy answered.
	Code string
	// Message is the scanner's message, or the start of the answer's body without one.
	Message string
	// RetryAfter is the Retry-After of the answer, zero when it had none.
	RetryAfter time.Duration
}

// Error names the status, the code and the message.
func (e *Error) Error() string {
	text := "scanner answered " + strconv.Itoa(e.Status)
	if e.Code != "" {
		text += " " + e.Code
	}
	if e.Message != "" {
		text += ": " + e.Message
	}
	return text
}

// Accepted is the answer of an asynchronous scanner: the scan runs, its report is
// fetched with [Client.Poll].
type Accepted struct {
	// ID identifies the scan.
	ID string
	// RetryAfter is when the scanner wants to be asked for the report.
	RetryAfter time.Duration
}

// ClientOption configures [NewClient].
type ClientOption func(*clientOptions)

type clientOptions struct {
	userAgent string
}

// WithUserAgent sets the User-Agent of every request.
func WithUserAgent(userAgent string) ClientOption {
	return func(o *clientOptions) { o.userAgent = userAgent }
}

// Client speaks the scanner contract to one scanner service.
//
// Its errors tell four things apart: an [*Error] is an answer of the scanner; an error
// matching [ErrNoAnswer] means there was none and the request can be repeated; an error
// matching [ErrContent] means the content to scan could not be read; an error matching
// the error of the caller's context means the caller gave up. Anything else is an answer
// that breaks the contract.
type Client struct {
	api           servicev1.ClientInterface
	maxAnswerSize int64
}

// NewClient returns a client for the scanner service at baseURL, an http or https URL,
// that sends its requests with hc. A scan is one streamed request that cannot be replayed, so hc should neither
// retry nor multiplex scans on one HTTP/2 connection. The timeout of a scan is the
// caller's context, hc should have none.
func NewClient(baseURL string, hc *http.Client, opts ...ClientOption) (*Client, error) {
	var o clientOptions
	for _, opt := range opts {
		opt(&o)
	}
	// Checked here, once: afterwards every request can be built, and an error of one is
	// an error of sending it.
	if parsed, err := url.Parse(baseURL); err != nil {
		return nil, fmt.Errorf("scanner client: %w", err)
	} else if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("scanner client: %q is not an http or https URL with a host", baseURL)
	}
	generated := []servicev1.ClientOption{servicev1.WithHTTPClient(hc)}
	if o.userAgent != "" {
		generated = append(generated, servicev1.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("User-Agent", o.userAgent)
			return nil
		}))
	}
	api, err := servicev1.NewClient(baseURL, generated...)
	if err != nil {
		return nil, fmt.Errorf("scanner client for %q: %w", baseURL, err)
	}
	return &Client{api: api, maxAnswerSize: MaxAnswerSize}, nil
}

// Capabilities returns what the scanner declares about itself. A scanner that is not
// ready answers with an [*Error] of status 503.
func (c *Client) Capabilities(ctx context.Context) (*scan.Capabilities, error) {
	const action = "get scanner capabilities"
	rsp, err := c.api.GetCapabilities(ctx)
	if err != nil {
		return nil, requestError(ctx, action, err)
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		return nil, readError(rsp)
	}
	var capabilities servicev1.Capabilities
	if err := c.readJSON(ctx, rsp, &capabilities); err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	converted, err := fromWireCapabilities(capabilities)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	return converted, nil
}

// Scan sends req to the scanner as one streamed upload. Exactly one of the report and
// the accepted scan is returned without an error. Any other answer is an [*Error].
//
// ctx bounds the whole request; cancelling it aborts a synchronous scan in the scanner
// and ends Scan even while the content of a part does not deliver. Every part's content
// is read once, from the first part to the last.
func (c *Client) Scan(ctx context.Context, req scan.Request) (*scan.Report, *Accepted, error) {
	const action = "send scan request"
	request, err := toWireRequest(req)
	if err != nil {
		return nil, nil, fmt.Errorf("scan request: %w", err)
	}

	// The upload has a context of its own: it also ends when the scanner has answered.
	uploadCtx, endUpload := context.WithCancel(ctx)
	defer endUpload()
	body, bodyWriter := io.Pipe()
	form := multipart.NewWriter(bodyWriter)
	written := make(chan error, 1)
	go func() {
		err := writeUpload(uploadCtx, form, &request, req.Target.Parts)
		// The first close decides what the reading side sees: this one, or the one below
		// when the scanner has answered while content was still being written.
		_ = bodyWriter.CloseWithError(err)
		written <- err
	}()

	var (
		report   *scan.Report
		accepted *Accepted
	)
	rsp, err := c.api.CreateScanWithBody(ctx, form.FormDataContentType(), body)
	if err != nil {
		err = requestError(ctx, action, err)
	} else {
		// The answer is read before the upload is given up: giving it up breaks the
		// connection the answer arrives on.
		report, accepted, err = c.readScanResponse(ctx, rsp, &req.Target)
		_ = rsp.Body.Close()
		err = withAction(action, err)
	}
	// A scanner may answer without reading the upload (429, 400). Nothing reads the pipe
	// then; ending the upload ends the goroutine. After a complete upload this changes
	// nothing.
	endUpload()
	_ = bodyWriter.CloseWithError(errAnswered)
	uploadErr := <-written

	switch {
	case err == nil:
		return report, accepted, nil
	case errors.Is(uploadErr, ErrContent):
		// The content is the cause of whatever the request ended with.
		return nil, nil, fmt.Errorf("%s: %w", action, uploadErr)
	default:
		return nil, nil, err
	}
}

// errAnswered ends an upload the scanner answered before it was complete.
var errAnswered = errors.New("the scanner answered before the upload was complete")

// Poll asks for the report of the accepted scan id. Exactly one of the report and the
// accepted scan (still running) is returned without an error. An unknown or expired id is
// an [*Error] of status 404, a failed scan one of status 500.
//
// Poll does not know the request the report answers: a caller that does checks the
// report against it with [ValidateReport].
func (c *Client) Poll(ctx context.Context, id string) (*scan.Report, *Accepted, error) {
	action := fmt.Sprintf("get scan %q", id)
	rsp, err := c.api.GetScan(ctx, id)
	if err != nil {
		return nil, nil, requestError(ctx, action, err)
	}
	defer rsp.Body.Close()
	report, accepted, err := c.readScanResponse(ctx, rsp, nil)
	if err != nil {
		return nil, nil, withAction(action, err)
	}
	return report, accepted, nil
}

// Changes returns the artifact digests whose state may have changed since cursor and the
// cursor to use next, as [scan.ChangeFeed] defines it. The error matches
// [scan.ErrUnsupported] when the scanner has no change feed.
func (c *Client) Changes(ctx context.Context, cursor string) (digests []string, next string, err error) {
	const action = "get scanner changes"
	var params servicev1.GetChangesParams
	if cursor != "" {
		params.Cursor = &cursor
	}
	rsp, err := c.api.GetChanges(ctx, &params)
	if err != nil {
		return nil, "", requestError(ctx, action, err)
	}
	defer rsp.Body.Close()
	switch rsp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, "", fmt.Errorf("%w: %w", scan.ErrUnsupported, readError(rsp))
	default:
		return nil, "", readError(rsp)
	}
	var changes servicev1.Changes
	if err := c.readJSON(ctx, rsp, &changes); err != nil {
		return nil, "", fmt.Errorf("%s: %w", action, err)
	}
	if err := validateChanges(changes.Digests, changes.NextCursor); err != nil {
		return nil, "", fmt.Errorf("%s: the scanner answered with invalid changes: %w", action, err)
	}
	return changes.Digests, changes.NextCursor, nil
}

// WriteAssessments writes triage decisions to the source of the findings of one
// artifact, as [scan.AssessmentWriter] defines it: resource names the artifact by its
// digest, and the results are one per decision, in their order. At most
// [MaxAssessments] decisions go into one call. The error matches [scan.ErrUnsupported]
// when the scanner writes no assessments back. After any error the caller does not
// know which decisions were written; writing them again is safe.
func (c *Client) WriteAssessments(
	ctx context.Context, resource scan.Resource, decisions []scan.AssessmentDecision,
) ([]scan.AssessmentResult, error) {
	const action = "write assessments back"
	request, err := toWireAssessments(resource, decisions)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	body, err := plugins.MarshalJSON(request)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	rsp, err := c.api.PutAssessmentsWithBody(ctx, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, requestError(ctx, action, err)
	}
	defer rsp.Body.Close()
	switch rsp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: %w", scan.ErrUnsupported, readError(rsp))
	default:
		return nil, readError(rsp)
	}
	var answer servicev1.AssessmentsResult
	if err := c.readJSON(ctx, rsp, &answer); err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	results := fromWireAssessmentResults(answer)
	if err := validateAssessmentResults(results, len(decisions)); err != nil {
		return nil, fmt.Errorf("%s: the scanner answered with invalid results: %w", action, err)
	}
	return results, nil
}

// requestError is the error of a request that was not answered.
func requestError(ctx context.Context, action string, err error) error {
	if ended := ctx.Err(); ended != nil {
		return callerError(action, ended, err)
	}
	// Whatever goes wrong on the way to the scanner or back is a *url.Error of the HTTP
	// client. Anything else did not come from sending the request.
	var transport *url.Error
	if errors.As(err, &transport) {
		return fmt.Errorf("%s: %w: %w", action, ErrNoAnswer, err)
	}
	return fmt.Errorf("%s: %w", action, err)
}

// callerError is the error of a request that ended because its caller's context did.
func callerError(action string, ended, err error) error {
	if errors.Is(err, ended) {
		return fmt.Errorf("%s: %w", action, err)
	}
	return fmt.Errorf("%s: %w: %w", action, ended, err)
}

// withAction says what was being done when err happened. An answer of the scanner
// speaks for itself.
func withAction(action string, err error) error {
	var answer *Error
	if err == nil || errors.As(err, &answer) {
		return err
	}
	return fmt.Errorf("%s: %w", action, err)
}

// writeUpload writes the multipart body of a scan request: the request part, then one
// content part per target part.
func writeUpload(ctx context.Context, form *multipart.Writer, request *servicev1.ScanRequest, parts []scan.Part) error {
	data, err := plugins.MarshalJSON(request)
	if err != nil {
		return err
	}
	part, err := createPart(form, partRequest, "application/json")
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	for i := range parts {
		if parts[i].Reference != nil {
			// The part of a reference target: the scanner fetches its content itself.
			continue
		}
		part, err := createPart(form, partContent, "application/octet-stream")
		if err != nil {
			return err
		}
		if err := copyContent(ctx, part, parts[i].Content); err != nil {
			return fmt.Errorf("target part %d: %w", i, err)
		}
	}
	return form.Close()
}

func createPart(form *multipart.Writer, name, contentType string) (io.Writer, error) {
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="`+name+`"`)
	header.Set("Content-Type", contentType)
	return form.CreatePart(header)
}

// uploadBuffers holds the buffers content is read into on its way into an upload.
var uploadBuffers = sync.Pool{New: func() any {
	buffer := make([]byte, blob.DefaultArchiveBlobBufferSize)
	return &buffer
}}

// chunk is a piece of content on its way from its reader to the upload.
type chunk struct {
	data []byte
	err  error // why the content ends with this chunk: io.EOF or a failure
}

// copyContent streams content to w and returns when ctx ends, even while the content
// does not deliver: a registry that stops sending must not hold an upload its caller
// has given up, or one the scanner has already answered.
//
// The content is therefore read by a goroutine of its own, one buffer at a time, and
// handed over. A read that never returns keeps that goroutine and its buffer, nothing
// else; it closes the content when the read does return.
//
// A failure of the content matches [ErrContent]; a failure of w is returned as it is.
//
// blob.Copy is not used: it verifies the digest of a blob that knows one, and a file
// blob computes its digest by reading the file, so every upload would read its content
// twice and hash it twice.
func copyContent(ctx context.Context, w io.Writer, content blob.ReadOnlyBlob) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	buffer := uploadBuffers.Get().(*[]byte)
	chunks, taken, done := make(chan chunk), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		reader, err := content.ReadCloser()
		if err != nil {
			select {
			case chunks <- chunk{err: err}:
			case <-ctx.Done():
			}
			return
		}
		for {
			n, err := fill(reader, *buffer)
			if err != nil {
				// The content ends here, one way or the other.
				if closeErr := reader.Close(); errors.Is(err, io.EOF) && closeErr != nil {
					err = closeErr
				}
			}
			select {
			case chunks <- chunk{data: (*buffer)[:n], err: err}:
			case <-ctx.Done():
				if err == nil {
					_ = reader.Close()
				}
				return
			}
			if err != nil {
				return
			}
			// The buffer is filled again only once the chunk has been written.
			select {
			case <-taken:
			case <-ctx.Done():
				_ = reader.Close()
				return
			}
		}
	}()

	// release returns the buffer once the reading goroutine is known to be done with it.
	release := func() {
		stop()
		<-done
		uploadBuffers.Put(buffer)
	}
	for {
		select {
		case <-ctx.Done():
			// The goroutine may sit in a read with the buffer: both are left to it.
			return ctx.Err()
		case next := <-chunks:
			if len(next.data) > 0 {
				if _, err := w.Write(next.data); err != nil {
					release()
					return err
				}
			}
			switch {
			case next.err == nil:
				select {
				case taken <- struct{}{}:
				case <-ctx.Done():
					return ctx.Err()
				}
			case errors.Is(next.err, io.EOF):
				release()
				return nil
			default:
				release()
				return fmt.Errorf("%w: %w", ErrContent, next.err)
			}
		}
	}
}

// fill reads from r until buffer is full or r ends or fails. Unlike io.ReadFull it
// returns the error of r as it is: content that breaks off with io.ErrUnexpectedEOF
// must not be taken for content that ended.
func fill(r io.Reader, buffer []byte) (n int, err error) {
	for n < len(buffer) && err == nil {
		var read int
		read, err = r.Read(buffer[n:])
		n += read
	}
	return n, err
}

// readScanResponse reads the answer to createScan and getScan.
// target is the target of the request the answer is for, nil when it is not known.
func (c *Client) readScanResponse(ctx context.Context, rsp *http.Response, target *scan.Target) (*scan.Report, *Accepted, error) {
	switch rsp.StatusCode {
	case http.StatusOK:
		var wireReport servicev1.ScanReport
		if err := c.readJSON(ctx, rsp, &wireReport); err != nil {
			return nil, nil, err
		}
		report, err := fromWireReport(&wireReport)
		if err == nil {
			// What the scanner declares is not known here: its capabilities are asked
			// for apart from a scan, and may be those of another replica.
			err = ValidateReport(report, target, nil)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("the scanner answered with an invalid report: %w", err)
		}
		return report, nil, nil
	case http.StatusAccepted:
		var wireAccepted servicev1.ScanAccepted
		if err := c.readJSON(ctx, rsp, &wireAccepted); err != nil {
			return nil, nil, err
		}
		if wireAccepted.ID == "" {
			return nil, nil, errors.New("the scanner accepted the scan without an id")
		}
		return nil, &Accepted{
			ID:         wireAccepted.ID,
			RetryAfter: time.Duration(max(wireAccepted.RetryAfterSeconds, 0)) * time.Second,
		}, nil
	default:
		return nil, nil, readError(rsp)
	}
}

// readJSON decodes the body of a successful answer straight from the connection: a
// report with SBOMs is large, and it is never held as a whole beside its decoded form.
// It reads at most the client's maximum answer size.
func (c *Client) readJSON(ctx context.Context, rsp *http.Response, v any) error {
	if !isJSON(rsp) {
		return fmt.Errorf("the scanner answered %d with content type %q, not JSON", rsp.StatusCode, rsp.Header.Get("Content-Type"))
	}
	body := &answerReader{reader: rsp.Body, limit: c.maxAnswerSize}
	err := json.UnmarshalRead(body, v)
	switch {
	case body.failed != nil:
		// The answer broke off: that is not an answer, whatever was decoded of it.
		const action = "read the scanner's answer"
		if ended := ctx.Err(); ended != nil {
			return callerError(action, ended, body.failed)
		}
		return fmt.Errorf("%s: %w: %w", action, ErrNoAnswer, body.failed)
	case body.tooLarge:
		return fmt.Errorf("the scanner's answer is larger than %d bytes", c.maxAnswerSize)
	case err != nil:
		return fmt.Errorf("decode the scanner's answer: %w", err)
	default:
		return nil
	}
}

// answerReader reads the body of an answer up to a limit and remembers whether reading
// failed, which a decoder reports no differently from a body that is not JSON.
type answerReader struct {
	reader   io.Reader
	limit    int64
	read     int64
	failed   error
	tooLarge bool
}

func (r *answerReader) Read(p []byte) (int, error) {
	// One byte beyond the limit is read to tell a body of exactly the limit from a larger one.
	rest := r.limit + 1 - r.read
	if rest <= 0 {
		r.tooLarge = true
		return 0, io.EOF
	}
	if int64(len(p)) > rest {
		p = p[:rest]
	}
	n, err := r.reader.Read(p)
	r.read += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		r.failed = err
	}
	return n, err
}

// readError turns an answer into an Error.
func readError(rsp *http.Response) *Error {
	answer := &Error{Status: rsp.StatusCode}
	if seconds, err := strconv.Atoi(rsp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		answer.RetryAfter = time.Duration(seconds) * time.Second
	}
	body, _ := io.ReadAll(io.LimitReader(rsp.Body, maxErrorBody))
	var wireError servicev1.Error
	if isJSON(rsp) && json.Unmarshal(body, &wireError) == nil && wireError.Error.Code != "" {
		answer.Code, answer.Message = wireError.Error.Code, wireError.Error.Message
		return answer
	}
	answer.Message = strings.TrimSpace(strings.ToValidUTF8(string(body), ""))
	return answer
}

func isJSON(rsp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(rsp.Header.Get("Content-Type"))
	return err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
}
