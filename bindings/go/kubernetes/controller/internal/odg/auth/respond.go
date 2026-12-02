package auth

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// apiPrefix starts the paths of the API whose errors have the Error shape of its
// contract. Everything else answers as the Python service did: with a line of text.
const apiPrefix = "/api/v2/"

// maxBody bounds the request bodies of the authentication routes. None of them needs
// one.
const maxBody = 64 << 10

// challenge is what a request without valid credentials is told to bring.
const challenge = `Bearer realm="odg"`

// retryAfter is when a request should come again that could not be decided because a
// provider was not reachable, in seconds.
const retryAfter = "5"

// answer is what a request is answered with.
type answer struct {
	status      int
	contentType string
	body        []byte
}

// write sends the answer. Nothing the authentication answers may be kept by a cache or
// taken for another type of content.
func (a answer) write(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Type", a.contentType)
	header.Set("Content-Length", strconv.Itoa(len(a.body)))
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// textAnswer is an answer with a line of text.
func textAnswer(status int, message string) answer {
	return answer{status: status, contentType: "text/plain; charset=utf-8", body: []byte(message + "\n")}
}

// jsonAnswer is an answer with a JSON document. The value is marshalled before anything
// is written: one that cannot be marshalled is a 500, not half an answer.
func jsonAnswer(status int, v any) answer {
	body, err := plugins.MarshalJSON(v)
	if err != nil {
		slog.Error("an answer of the authentication cannot be marshalled", "error", err)
		return textAnswer(http.StatusInternalServerError, "internal error")
	}
	return answer{status: status, contentType: "application/json", body: body}
}

// writeJSON answers with a JSON document.
func writeJSON(w http.ResponseWriter, status int, v any) {
	jsonAnswer(status, v).write(w)
}

// errorCodes are the codes of the Error of the API contract by status.
var errorCodes = map[int]odgv2.ErrorCode{
	http.StatusBadRequest:          odgv2.ErrorCodeInvalidArgument,
	http.StatusUnauthorized:        odgv2.ErrorCodeUnauthenticated,
	http.StatusForbidden:           odgv2.ErrorCodePermissionDenied,
	http.StatusNotFound:            odgv2.ErrorCodeNotFound,
	http.StatusConflict:            odgv2.ErrorCodeConflict,
	http.StatusInternalServerError: odgv2.ErrorCodeInternal,
	http.StatusServiceUnavailable:  odgv2.ErrorCodeInternal,
}

// refuse answers a request that is not served: with the Error of the contract for a
// route of the API, and with a line of text for every other route.
func refuse(w http.ResponseWriter, r *http.Request, status int, message string) {
	switch status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", challenge)
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", retryAfter)
	}
	if strings.HasPrefix(r.URL.Path, apiPrefix) {
		jsonAnswer(status, odgv2.Error{Error: odgv2.ErrorDetail{Code: errorCodes[status], Message: message}}).write(w)
		return
	}
	textAnswer(status, message).write(w)
}

// drain reads the body of a request to its end, up to maxBody, and reports whether it
// was that small. Only a request that was read whole is noticed to have been given up.
func drain(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		refuse(w, r, http.StatusBadRequest, "the request body cannot be read, or is larger than "+strconv.Itoa(maxBody)+" bytes")
		return nil, false
	}
	return body, true
}
