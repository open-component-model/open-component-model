package legacy

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// maxBody bounds the body of a request. An extension uploads the findings of one
// artefact per request; the bound leaves room for tens of thousands of them.
const maxBody = 32 << 20

// The content types of the answers.
const (
	contentJSON = "application/json"
	// contentText is what aiohttp answers an error with.
	contentText = "text/plain; charset=utf-8"
)

// answer is what a request is answered with: a status and a body, or none.
type answer struct {
	status      int
	contentType string
	body        []byte
}

// write sends the answer. A client is told not to take the body for anything else than
// what its content type says.
func (a answer) write(w http.ResponseWriter) {
	header := w.Header()
	if a.contentType != "" {
		header.Set("Content-Type", a.contentType)
	}
	header.Set("Content-Length", strconv.Itoa(len(a.body)))
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// jsonAnswer returns the answer with a value as its JSON document. The value is
// marshalled before anything is written.
func jsonAnswer(status int, v any) (answer, error) {
	body, err := plugins.MarshalJSON(v)
	if err != nil {
		return answer{}, fmt.Errorf("marshalling the answer: %w", err)
	}
	return answer{status: status, contentType: contentJSON, body: body}, nil
}

// emptyAnswer returns an answer without body, as odg-core gives for writes.
func emptyAnswer(status int) answer {
	return answer{status: status}
}

// textAnswer returns the answer odg-core gives for an error: the status and a text.
func textAnswer(status int, message string) answer {
	return answer{status: status, contentType: contentText, body: []byte(message)}
}

// failure is an error of a request with the status odg-core answers it with.
type failure struct {
	status  int
	message string
}

func (f *failure) Error() string {
	return f.message
}

func failf(status int, format string, args ...any) error {
	return &failure{status: status, message: fmt.Sprintf(format, args...)}
}

func badRequestf(format string, args ...any) error {
	return failf(http.StatusBadRequest, format, args...)
}

func notFoundf(format string, args ...any) error {
	return failf(http.StatusNotFound, format, args...)
}

// errorAnswer returns the answer to a request that failed: the status of the failure and
// its text when it is an error of the request, and a 500 without detail otherwise.
func errorAnswer(r *http.Request, err error) answer {
	var failed *failure
	switch {
	case errors.As(err, &failed):
		return textAnswer(failed.status, failed.message)
	case errors.Is(err, service.ErrInvalidArgument):
		return textAnswer(http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrPermissionDenied):
		return textAnswer(http.StatusForbidden, err.Error())
	case errors.Is(err, service.ErrNotFound):
		return textAnswer(http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrConflict):
		return textAnswer(http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrRepositoryNotAllowed):
		return textAnswer(http.StatusUnprocessableEntity, err.Error())
	}
	if r.Context().Err() != nil {
		// The caller is gone or the process shuts down: nobody reads the answer.
		slog.InfoContext(r.Context(), "a request of the legacy API was given up", "route", r.Pattern, "error", err)
	} else {
		slog.ErrorContext(r.Context(), "a request of the legacy API failed", "route", r.Pattern, "error", err)
	}
	return textAnswer(http.StatusInternalServerError, "500: Internal Server Error")
}

// request is what a handler is given of a request: who asks, the query and the body,
// which was read to its end.
type request struct {
	// caller is who asks, with every role it holds.
	caller auth.Principal
	// principal is who the request is served as: the caller, and for a request that
	// names a tenant the caller with its roles for that tenant alone (see tenants.go).
	principal auth.Principal
	// tenant is the tenant the request names with its parameter, nil when it names none.
	tenant *string
	query  url.Values
	body   []byte
}

// handler serves one route.
type handler func(r *http.Request, in *request) (answer, error)

// param returns a query parameter that is required, as odg-core's util.param does.
func (in *request) param(name string) (string, error) {
	if !in.query.Has(name) {
		return "", badRequestf("The %s parameter is required.", name)
	}
	return in.query.Get(name), nil
}

// flag returns a boolean query parameter in the spellings odg-core reads.
func (in *request) flag(name string) (bool, error) {
	if !in.query.Has(name) {
		return false, nil
	}
	switch in.query.Get(name) {
	case "true", "True", "t", "yes", "y", "1", "on":
		return true, nil
	case "false", "False", "f", "no", "n", "0", "off":
		return false, nil
	}
	return false, badRequestf("The value of the parameter %s must be a boolean value.", name)
}

// decode reads the body of a request into v. Members v does not know are ignored, as the
// Python decoders ignore them.
func (in *request) decode(v any) error {
	if len(in.body) == 0 {
		return badRequestf("a request body is required: a JSON document")
	}
	if err := json.Unmarshal(in.body, v); err != nil {
		return badRequestf("the request body cannot be read: %v", err)
	}
	return nil
}

// readBody reads the body of a request to its end, up to the bound. Only then does the
// server notice a caller that goes away, and cancel the context of the request.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, failf(http.StatusRequestEntityTooLarge, "the request body is larger than %d bytes", tooLarge.Limit)
		}
		return nil, badRequestf("the request body cannot be read: %v", err)
	}
	return body, nil
}
