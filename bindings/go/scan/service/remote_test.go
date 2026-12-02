package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// asyncScanner is a scanner service that accepts every scan for later, written against
// the generated server interface as a scanner in another code base would be.
type asyncScanner struct {
	t             *testing.T
	pollsUntilRun int64 // polls answered 202 before the report
	retryAfter    int64
	failure       *servicev1.Error
	failureStatus int

	uploaded atomic.Int64
	polls    atomic.Int64
}

var _ servicev1.ServerInterface = (*asyncScanner)(nil)

func (s *asyncScanner) write(w http.ResponseWriter, status int, v any) {
	data, err := plugins.MarshalJSON(v)
	if err != nil {
		s.t.Error(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *asyncScanner) GetCapabilities(w http.ResponseWriter, _ *http.Request) {
	s.write(w, http.StatusOK, servicev1.Capabilities{Name: "async", Version: "2", FindingTypes: []string{"finding/vulnerability"}})
}

func (s *asyncScanner) GetChanges(w http.ResponseWriter, _ *http.Request, _ servicev1.GetChangesParams) {
	s.write(w, http.StatusOK, servicev1.Changes{Digests: []string{}})
}

func (s *asyncScanner) PutAssessments(w http.ResponseWriter, _ *http.Request) {
	s.write(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: CodeNotFound, Message: "no write-back"}})
}

func (s *asyncScanner) CreateScan(w http.ResponseWriter, r *http.Request) {
	n, _ := io.Copy(io.Discard, r.Body)
	s.uploaded.Add(n)
	s.write(w, http.StatusAccepted, servicev1.ScanAccepted{ID: "scan-1", RetryAfterSeconds: s.retryAfter})
}

func (s *asyncScanner) GetScan(w http.ResponseWriter, _ *http.Request, id string) {
	polls := s.polls.Add(1)
	switch {
	case id != "scan-1":
		s.write(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: CodeNotFound, Message: "unknown scan"}})
	case polls <= s.pollsUntilRun:
		s.write(w, http.StatusAccepted, servicev1.ScanAccepted{ID: id, RetryAfterSeconds: s.retryAfter})
	case s.failure != nil:
		s.write(w, s.failureStatus, s.failure)
	default:
		report, err := toWireReport(fullReport())
		if err != nil {
			s.t.Error(err)
		}
		s.write(w, http.StatusOK, report)
	}
}

func remoteFor(t *testing.T, s servicev1.ServerInterface) *remote {
	t.Helper()
	server := httptest.NewServer(servicev1.Handler(s))
	t.Cleanup(server.Close)
	r, ok := NewRemote(clientFor(t, server.URL)).(*remote)
	require.True(t, ok)
	require.Equal(t, 2*time.Second, r.minPollInterval)
	r.minPollInterval = time.Millisecond
	return r
}

func TestRemotePollsUntilTheReportArrives(t *testing.T) {
	service := &asyncScanner{t: t, pollsUntilRun: 2}
	remote := remoteFor(t, service)

	capabilities, err := remote.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, scan.Capabilities{Name: "async", Version: "2", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, capabilities)

	report, err := remote.Scan(t.Context(), sbomRequest())
	require.NoError(t, err)
	require.Equal(t, fullReport(), report)
	require.EqualValues(t, 3, service.polls.Load(), "202, 202, then the report")
	require.Positive(t, service.uploaded.Load())
}

func TestRemoteWaitsAsLongAsTheScannerAsks(t *testing.T) {
	service := &asyncScanner{t: t, retryAfter: 1}
	remote := remoteFor(t, service)

	started := time.Now()
	_, err := remote.Scan(t.Context(), sbomRequest())
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(started), time.Second)
	require.EqualValues(t, 1, service.polls.Load())
}

func TestRemoteStopsWithTheContext(t *testing.T) {
	service := &asyncScanner{t: t, pollsUntilRun: 1 << 30}
	remote := remoteFor(t, service)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := remote.Scan(ctx, fileRequest([]byte("content")))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Positive(t, service.polls.Load())
}

func TestRemoteFailedScan(t *testing.T) {
	service := &asyncScanner{
		t:             t,
		failure:       &servicev1.Error{Error: servicev1.ErrorDetail{Code: CodeInternal, Message: "import failed"}},
		failureStatus: http.StatusInternalServerError,
	}
	remote := remoteFor(t, service)

	_, err := remote.Scan(t.Context(), fileRequest([]byte("content")))
	var answer *Error
	require.ErrorAs(t, err, &answer)
	require.Equal(t, &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "import failed"}, answer)
	require.NotErrorIs(t, err, scan.ErrBusy)
	require.NotErrorIs(t, err, scan.ErrUnsupported)
}

func TestRemoteMapsAnswersToScanErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"busy", fmt429(), scan.ErrBusy},
		{"unsupported", fmt.Errorf("%w: no java", scan.ErrUnsupported), scan.ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) { return nil, tt.err }}
			_, client, _ := serve(t, scanner, 1)

			_, err := NewRemote(client).Scan(t.Context(), fileRequest([]byte("content")))
			require.ErrorIs(t, err, tt.want)
			var answer *Error
			require.ErrorAs(t, err, &answer, "the scanner's answer stays in the chain")
		})
	}

	t.Run("transport error", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		client := clientFor(t, server.URL)
		server.Close()
		remote := NewRemote(client)
		_, err := remote.Scan(t.Context(), fileRequest([]byte("content")))
		require.ErrorIs(t, err, ErrNoAnswer, "what the client says about the request is passed on unchanged")
		var answer *Error
		require.NotErrorAs(t, err, &answer)
		require.NotErrorIs(t, err, scan.ErrBusy)

		_, err = remote.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNoAnswer)
	})

	t.Run("content error", func(t *testing.T) {
		_, client, _ := serve(t, &stubScanner{}, 1)
		broken := errors.New("registry connection lost")
		request := fileRequest(nil)
		request.Target.Parts[0].Content = blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return nil, broken })
		_, err := NewRemote(client).Scan(t.Context(), request)
		require.ErrorIs(t, err, ErrContent)
		require.ErrorIs(t, err, broken)
	})

	t.Run("caller deadline", func(t *testing.T) {
		service := &asyncScanner{t: t, pollsUntilRun: 1 << 30, retryAfter: 60}
		remote := remoteFor(t, service)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := remote.Scan(ctx, fileRequest([]byte("content")))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrNoAnswer)
	})

	t.Run("not ready", func(t *testing.T) {
		scanner := &stubScanner{capabilities: func() (scan.Capabilities, error) { return scan.Capabilities{}, errors.New("starting") }}
		_, client, _ := serve(t, scanner, 1)
		_, err := NewRemote(client).Capabilities(t.Context())
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusServiceUnavailable, answer.Status)
	})
}

func fmt429() error { return fmt.Errorf("%w: upstream", scan.ErrBusy) }
