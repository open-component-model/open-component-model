//go:build wasip1

// Command netguest is a portable (WebAssembly) test plugin that exercises the
// host-brokered outbound-connection filesystems (/net/tcp, /net/tls). Its
// exports open a connection file, optionally perform a tiny HTTP/1.1 exchange
// over it, and report the outcome via the structured response -- so the host
// test can assert the OutboundConnection gate, connection independence, eager close, and
// the leak-backstop sweep.
//
// It applies the Go-wasip1 workaround documented in ADR 0036: a connection file
// obtained from os.Open must be re-wrapped as net.FileConn(os.NewFile(fd, name))
// to dodge golang/go#84146.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o netguest.wasm ./internal/netguest
package main

import (
	"bufio"
	"net"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

func main() {}

const (
	abiRoot = "/abi"
	tcpRoot = "/net/tcp"
)

// Fetch opens a /net/tcp connection to the target given in the request's
// ResourceName and performs an HTTP/1.1 GET of "/". The ResourceVersion selects
// the lifecycle mode:
//
//   - "close"   (default): close the connection file explicitly after the GET.
//   - "noclose":           deliberately leave the connection open (tests the
//     host's leak-backstop sweep).
//
// The response Digest reports "ok:<first-line>" on success or "err:<reason>".
//
//go:wasmexport Fetch
func Fetch() {
	target := reqField()
	mode := reqMode()

	if mode == "noclose" {
		// Deliberately open a connection and return WITHOUT closing it, to
		// exercise the host's leak-backstop sweep. We do not route it through
		// net/http (whose Body.Close would close the connection); we just open
		// and abandon it.
		_, _, err := connect(target)
		digest := "opened"
		if err != nil {
			digest = "err:" + err.Error()
		}
		writeOutput(portable.Response{ResourceName: "fetch", ResourceVersion: mode, Digest: digest})
		return
	}

	line, err := fetchOnce(target, true)
	digest := "ok:" + line
	if err != nil {
		digest = "err:" + err.Error()
	}
	writeOutput(portable.Response{ResourceName: "fetch", ResourceVersion: mode, Digest: digest})
}

// OpenTwice opens the SAME target twice without closing in between and reports
// whether both opens produced independent, usable connections. It proves that a
// repeated open dials a fresh connection (no dedup). Both are left to the host's
// sweep to close.
//
//go:wasmexport OpenTwice
func OpenTwice() {
	target := reqField()
	_, _, err1 := connect(target)
	_, _, err2 := connect(target)
	digest := "first=" + ok(err1) + ";second=" + ok(err2)
	writeOutput(portable.Response{ResourceName: "opentwice", ResourceVersion: "", Digest: digest})
}

// fetchOnce dials target via /net/tcp, does one HTTP/1.1 GET of "/", and returns
// the status line. If closeIt is true the connection file is closed explicitly
// (the eager-close path); if false the connection is intentionally leaked.
func fetchOnce(target string, closeIt bool) (string, error) {
	conn, f, err := connect(target)
	if err != nil {
		return "", err
	}
	if closeIt {
		// Close the underlying connection FILE (not just the net.Conn wrapper):
		// the host's eager-close path keys off the file, and the #84146
		// workaround duplicates the fd, so closing only the wrapper would leave
		// the host connection for the sweep. Closing f triggers eager close.
		defer func() { _ = conn.Close(); _ = f.Close() }()
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+target+"/", nil)
	if err != nil {
		return "", err
	}
	if err := req.Write(conn); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	return strings.TrimSpace(resp.Status), nil
}

// connect opens the connection file and applies the golang/go#84146 workaround:
// net.FileConn on a file from os.Open dereferences a nil pointer in the Go
// wasip1 runtime, so the fd must be re-wrapped via os.NewFile first. It returns
// both the net.Conn (for I/O) and the underlying file (so the caller can close
// the host connection via the eager-close path).
func connect(target string) (net.Conn, *os.File, error) {
	f, err := os.OpenFile(path.Join(tcpRoot, target), os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	conn, err := net.FileConn(os.NewFile(f.Fd(), f.Name()))
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return conn, f, nil
}

func reqField() string { return readRequest().ResourceName }
func reqMode() string  { return readRequest().ResourceVersion }

func readRequest() portable.Request {
	var req portable.Request
	b, err := os.ReadFile(path.Join(abiRoot, portable.DescriptorInput))
	if err != nil {
		os.Exit(1)
	}
	if len(b) > 0 {
		_ = cbor.Unmarshal(b, &req)
	}
	return req
}

func ok(err error) string {
	if err == nil {
		return "ok"
	}
	return "err"
}

func writeOutput(v any) {
	b, err := cbor.Marshal(v)
	if err != nil {
		os.Exit(1)
	}
	f, err := os.OpenFile(path.Join(abiRoot, portable.DescriptorOutput), os.O_WRONLY, 0)
	if err != nil {
		os.Exit(1)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		os.Exit(1)
	}
	_ = f.Close()
}
