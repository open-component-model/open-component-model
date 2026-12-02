package odgapiserver

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	openapitypes "github.com/oapi-codegen/runtime/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metatable "k8s.io/apimachinery/pkg/api/meta/table"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
)

const (
	// headerRetryAfter is the header the service says with when to ask again.
	headerRetryAfter = "Retry-After"
	// defaultRetryAfter is when a client is told to ask again when the service is busy
	// and does not say when.
	defaultRetryAfter = 5
	// maxRetryAfter bounds what the service can make a client wait.
	maxRetryAfter = 600
	// maxErrorMessage bounds the message of the service that is passed on.
	maxErrorMessage = 1024
)

// upstream is the Open Delivery Gear service as the adapters ask it.
type upstream struct {
	client odgv2.ClientWithResponsesInterface
	// timeout bounds one request.
	timeout time.Duration
}

// bounded returns the context of one request to the service.
func (u upstream) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, u.timeout)
}

// unanswered returns the error for a request the service did not answer. ctx is the
// context of the request of the Kubernetes client, without the bound of [upstream].
//
// The cause is logged and not passed on: it names addresses and files of this process,
// which are nothing a reader of a namespace needs to see.
func unanswered(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		// The client went away, or the generic server ended the request.
		return apierrors.NewTimeoutError("the request ended before the Open Delivery Gear service answered", 0)
	case errors.Is(err, context.DeadlineExceeded):
		slog.WarnContext(ctx, "the Open Delivery Gear service did not answer in time", "error", err)
		return apierrors.NewTimeoutError("the Open Delivery Gear service did not answer in time", defaultRetryAfter)
	default:
		slog.WarnContext(ctx, "the Open Delivery Gear service cannot be reached", "error", err)
		return apierrors.NewServiceUnavailable("the Open Delivery Gear service cannot be reached")
	}
}

// refused returns the error for an answer of the service that is not the one a request
// was sent for. name is the name of the object a get asked for, and empty for a list.
func refused(ctx context.Context, response *http.Response, body []byte, resource schema.GroupResource, name string) error {
	status := response.StatusCode
	code, message := errorOf(body)
	described := strconv.Itoa(status) + " " + http.StatusText(status)
	if message != "" {
		described = fmt.Sprintf("%d %s: %s", status, code, message)
	}

	switch {
	case status == http.StatusNotFound && name != "":
		return apierrors.NewNotFound(resource, name)
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		// 422 is how the service says that it understood a request and refuses what it
		// names (a repository a tenant may not read, for example). For the reader that
		// is a request that cannot be answered as it was asked, with the reason of the
		// service: BadRequest. The Invalid of Kubernetes, which shares the status 422,
		// is about the fields of an object a client submitted, and a reader submits
		// none; kubectl would print it as "The <kind> <name> is invalid".
		switch {
		case message == "":
			message = "the Open Delivery Gear service refused the request"
		case status == http.StatusUnprocessableEntity && code != "":
			message = string(code) + ": " + message
		}
		return apierrors.NewBadRequest(message)
	case status == http.StatusTooManyRequests:
		return apierrors.NewTooManyRequests("the Open Delivery Gear service is busy", int(retryAfter(response, defaultRetryAfter)))
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// Not the reader's fault and nothing the reader can change: the service does
		// not accept the identity of this server. Answering Forbidden would send the
		// reader looking for a missing Kubernetes role.
		slog.ErrorContext(ctx, "the Open Delivery Gear service does not accept the identity of the aggregated API server",
			"status", status, "code", string(code), "message", message)
		return apierrors.NewInternalError(fmt.Errorf(
			"the Open Delivery Gear service does not accept the identity of the aggregated API server (%s); "+
				"its configuration must grant that identity a reading role for the tenants of this cluster", described))
	case status >= http.StatusInternalServerError:
		slog.WarnContext(ctx, "the Open Delivery Gear service failed", "status", status, "code", string(code), "message", message)
		unavailable := apierrors.NewServiceUnavailable("the Open Delivery Gear service is not available (" + described + ")")
		if seconds := retryAfter(response, 0); seconds > 0 {
			unavailable.ErrStatus.Details = &metav1.StatusDetails{RetryAfterSeconds: seconds}
		}
		return unavailable
	default:
		slog.ErrorContext(ctx, "unexpected answer of the Open Delivery Gear service", "status", status, "code", string(code), "message", message)
		return apierrors.NewInternalError(fmt.Errorf("unexpected answer of the Open Delivery Gear service (%s)", described))
	}
}

// errorOf returns code and message of the error an answer carries; both are empty when
// the body is no error of the contract (the answer of a proxy, for example).
func errorOf(body []byte) (odgv2.ErrorCode, string) {
	var answer odgv2.Error
	if err := json.Unmarshal(body, &answer); err != nil {
		return "", ""
	}
	message := strings.TrimSpace(answer.Error.Message)
	if len(message) > maxErrorMessage {
		message = message[:maxErrorMessage] + "…"
	}
	return answer.Error.Code, message
}

// retryAfter returns the seconds the service asks a client to wait, at most
// [maxRetryAfter], and fallback when it names none.
func retryAfter(response *http.Response, fallback int32) int32 {
	seconds, err := strconv.ParseInt(strings.TrimSpace(response.Header.Get(headerRetryAfter)), 10, 32)
	if err != nil || seconds <= 0 {
		return fallback
	}
	if seconds > maxRetryAfter {
		return maxRetryAfter
	}
	return int32(seconds)
}

// objectUID returns the UID of an object. Nothing is stored, so the UID is derived from
// what identifies the object: the first 16 bytes of the SHA-256 of
// "<resource>/<namespace>/<name>", marked as a UUID of version 8. It is the same in
// every answer and on every replica.
func objectUID(resource, namespace, name string) types.UID {
	sum := sha256.Sum256([]byte(resource + "/" + namespace + "/" + name))
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x80 // version 8: the bits are the application's
	id[8] = id[8]&0x3f | 0x80 // the variant of RFC 9562
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16]))
}

// timeOf converts a time of the service; the zero time is no time.
func timeOf(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	converted := metav1.NewTime(t)
	return &converted
}

// optionalTime converts a time the service may leave out.
func optionalTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	return timeOf(*t)
}

// optionalDate converts a day the service may leave out to YYYY-MM-DD.
func optionalDate(d *openapitypes.Date) string {
	if d == nil {
		return ""
	}
	return d.String()
}

// age is the cell of a time: how long ago it was, or nothing.
func age(t *metav1.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return metatable.ConvertToHumanReadableDateType(*t)
}

// itemID parses the name of an object that is named by a numeric id of the service.
func itemID(name string) (int64, bool) {
	id, err := strconv.ParseInt(name, 10, 64)
	// Only the canonical spelling is a name: "+7" and "007" name nothing.
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == name
}
