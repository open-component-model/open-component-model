package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
)

// blockingScanner returns a scanner whose scan closes entered and then waits for its
// request to be cancelled, which it tells by closing cancelled.
//
// It also stops waiting when giveUp is called. A test registers giveUp as a cleanup
// after it has made its server, so that it runs before the server is closed: a server
// waits for its requests when it is closed, and a scan that was never cancelled would
// turn the failure of the test into a hang of the test binary.
func blockingScanner() (scanner *stubScanner, entered, cancelled chan struct{}, giveUp func()) {
	entered, cancelled = make(chan struct{}), make(chan struct{})
	over := make(chan struct{})
	scanner = &stubScanner{scan: func(ctx context.Context, _ scan.Request) (*scan.Report, error) {
		close(entered)
		select {
		case <-ctx.Done():
			close(cancelled)
			return nil, ctx.Err()
		case <-over:
			return nil, errors.New("the test ended before the scan was cancelled")
		}
	}}
	return scanner, entered, cancelled, sync.OnceFunc(func() { close(over) })
}

// requireClosedChannel fails the test with message unless ch is closed within ten
// seconds. The time is what a failure takes, not something a passing test waits for.
func requireClosedChannel(t *testing.T, ch <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal(message)
	}
}

// fileUpload returns the multipart body of a valid scan of one file, and its content
// type.
func fileUpload(t *testing.T) (body []byte, contentType string) {
	t.Helper()
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	for _, part := range []rawPart{{partRequest, []byte(validRequest)}, {partContent, []byte("content")}} {
		writer, err := form.CreateFormField(part.name)
		require.NoError(t, err)
		_, err = writer.Write(part.body)
		require.NoError(t, err)
	}
	require.NoError(t, form.Close())
	return upload.Bytes(), form.FormDataContentType()
}

// pipeListener hands a server the connections a test makes with net.Pipe. On such a
// connection a write returns when the server has read it, so that the test decides what
// the server has seen at every moment.
type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
	closing     sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closing.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

// TestScanIsCancelledWhenTheEndOfTheBodyArrivesBehindTheLastPart: a server notices that
// a caller has gone away, and cancels the context of its request, only once the request
// body has been read to its end. The end of a chunked body is a chunk of its own, which
// can arrive a moment behind the closing boundary of the upload. A handler that stops
// reading at that boundary starts a scan nothing ever cancels.
func TestScanIsCancelledWhenTheEndOfTheBodyArrivesBehindTheLastPart(t *testing.T) {
	scanner, entered, cancelled, giveUp := blockingScanner()
	listener := &pipeListener{connections: make(chan net.Conn, 1), closed: make(chan struct{})}
	server := &http.Server{Handler: NewHandler(scanner, 1, t.TempDir()), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		giveUp()
		_ = server.Close()
		<-served
	})

	upload, contentType := fileUpload(t)
	caller, accepted := net.Pipe()
	listener.connections <- accepted
	t.Cleanup(func() { _ = caller.Close() })
	// Nothing below waits longer than this: a write the server does not read fails.
	require.NoError(t, caller.SetDeadline(time.Now().Add(10*time.Second)))

	// The whole upload, closing boundary included, as one chunk. The body does not end
	// with it.
	_, err := fmt.Fprintf(caller, "POST /v1/scans HTTP/1.1\r\nHost: scanner\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
		contentType, len(upload), upload)
	require.NoError(t, err)
	// The end of the body. On this connection the write returns only when the server
	// has read it, and before the scan nobody but the handler reads.
	_, err = caller.Write([]byte("0\r\n\r\n"))
	require.NoError(t, err, "the handler did not read the upload to the end of the request body")
	requireClosedChannel(t, entered, "the scan did not reach the scanner")

	// The caller goes away.
	require.NoError(t, caller.Close())
	requireClosedChannel(t, cancelled, "the scan was not cancelled in the scanner when its caller went away")
}

// TestUploadDoesNotGoOnBehindItsLastPart: nothing but the end of the body belongs
// behind the closing boundary of an upload.
func TestUploadDoesNotGoOnBehindItsLastPart(t *testing.T) {
	scanner := &stubScanner{}
	server, _, dir := serve(t, scanner, 1)
	upload, contentType := fileUpload(t)

	// A few bytes behind the closing boundary are an epilogue, and ignored.
	status, _, _ := post(t, server.URL, contentType, bytes.NewReader(append(bytes.Clone(upload), "\r\nthe end\r\n"...)))
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, scanner.scans.Load())

	// An upload that goes on and on is not one of the contract, and is not read on.
	endless := append(bytes.Clone(upload), bytes.Repeat([]byte("x"), 2*maxUploadEpilogue)...)
	status, _, wireError := post(t, server.URL, contentType, bytes.NewReader(endless))
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, CodeInvalidArgument, wireError.Code)
	require.Contains(t, wireError.Message, "the upload does not end after its content parts")
	require.EqualValues(t, 1, scanner.scans.Load(), "an invalid upload never reaches the scanner")
	requireEmptyDir(t, dir)
}
