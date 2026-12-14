package retry

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// resumable reports whether the body of resp can be continued with a range
// request after it failed mid-stream: a complete (200) GET response of known,
// unencoded length that the client did not ask a range of itself, with a
// validator that pins the content (a strong ETag, or else Last-Modified).
func resumable(req *http.Request, resp *http.Response) bool {
	if req.Method != http.MethodGet || resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return false
	}
	if req.Header.Get("Range") != "" || resp.Uncompressed {
		return false
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return false
	}
	return strongETag(resp.Header.Get("ETag")) != "" || resp.Header.Get("Last-Modified") != ""
}

func strongETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return ""
	}
	return etag
}

// resumingBody streams a response body and, when a read fails with an error
// the policy retries, requests the rest of the content with
// "Range: bytes=<read>-" and continues from there, so the reader never sees
// the failure. The resumed request is conditional on the validator of the
// first response, so a changed resource is never stitched together.
//
// Resumes are bounded by the same policy that bounds the request retries.
// When the content cannot be resumed (no 206, a different range or length, a
// changed resource), the original read error is returned.
type resumingBody struct {
	t    *Transport
	req  *http.Request
	body io.ReadCloser

	read, total   int64
	etag, lastMod string
	attempt       int
}

func newResumingBody(t *Transport, req *http.Request, resp *http.Response) *resumingBody {
	return &resumingBody{
		t:       t,
		req:     req,
		body:    resp.Body,
		total:   resp.ContentLength,
		etag:    strongETag(resp.Header.Get("ETag")),
		lastMod: resp.Header.Get("Last-Modified"),
	}
}

func (b *resumingBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.read += int64(n)
	if err == nil || err == io.EOF || b.read >= b.total {
		return n, err
	}
	if resumeErr := b.resume(err); resumeErr != nil {
		return n, err
	}
	return n, nil
}

func (b *resumingBody) Close() error {
	return b.body.Close()
}

// resume replaces the failed body with the rest of the content. The policy
// decides after every failed try, from the read error, the error of the range
// request, or its response status, whether and when to try again. It returns
// a non-nil error when the policy gives up or the context ends; the caller
// then reports the original read error.
func (b *resumingBody) resume(readErr error) error {
	ctx := b.req.Context()
	policy := b.t.policy()
	var resp *http.Response
	err := readErr
	for {
		wait, policyErr := policy.Retry(b.attempt, resp, err)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if policyErr != nil || wait < 0 {
			return readErr
		}
		b.attempt++
		slog.WarnContext(ctx, "http: resuming response body after transient error",
			"url", redactedURL(b.req), "offset", b.read, "total", b.total, "attempt", b.attempt, "error", readErr)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		resp, err = b.t.roundTrip(b.rangeRequest())
		if err != nil {
			resp = nil
			continue
		}
		if acceptErr := b.accept(resp); acceptErr != nil {
			// A 5xx, 429 or 408 may succeed on a later try; any other answer
			// (200, 412, a different range) makes the policy stop.
			slog.DebugContext(ctx, "http: response body cannot be resumed", "url", redactedURL(b.req), "reason", acceptErr)
			continue
		}
		_ = b.body.Close()
		b.body = resp.Body
		return nil
	}
}

func (b *resumingBody) rangeRequest() *http.Request {
	r := b.req.Clone(b.req.Context())
	r.Header.Set("Range", "bytes="+strconv.FormatInt(b.read, 10)+"-")
	if b.etag != "" {
		r.Header.Set("If-Match", b.etag)
	} else {
		r.Header.Set("If-Unmodified-Since", b.lastMod)
	}
	return r
}

// accept checks that resp continues the content exactly where it broke off.
func (b *resumingBody) accept(resp *http.Response) error {
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("resuming %s at byte %d: server answered %d instead of 206", redactedURL(b.req), b.read, resp.StatusCode)
	}
	want := fmt.Sprintf("bytes %d-%d/%d", b.read, b.total-1, b.total)
	if got := resp.Header.Get("Content-Range"); got != want {
		return fmt.Errorf("resuming %s: Content-Range %q, expected %q", redactedURL(b.req), got, want)
	}
	if b.etag != "" && resp.Header.Get("ETag") != "" && resp.Header.Get("ETag") != b.etag {
		return fmt.Errorf("resuming %s: content changed (ETag %s, expected %s)", redactedURL(b.req), resp.Header.Get("ETag"), b.etag)
	}
	return nil
}

func redactedURL(req *http.Request) string {
	u := *req.URL
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}
