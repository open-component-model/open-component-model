package portable

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"

	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// netDialTimeoutQuantum is how long a single emulated-nonblocking Read/Write is
// allowed to block before it is reported as EAGAIN. A Go-wasip1 guest presents
// the connection as a non-blocking socket (see connFile.IsNonblock), so the host
// must not park the single wasm thread indefinitely: it arms this short deadline
// per call and translates a deadline timeout into EAGAIN, letting the guest's
// runtime poll and run other goroutines. It is a liveness quantum, not a total
// I/O timeout.
const netDialTimeoutQuantum = 250 * time.Millisecond

// netProto is a network transport a netFS can broker.
type netProto int

const (
	// protoTCP brokers a plain TCP connection (mounted at /net/tcp).
	protoTCP netProto = iota
	// protoTLS brokers a TLS connection terminated at the host; the guest sees
	// cleartext (mounted at /net/tls).
	protoTLS
)

// connRegistry tracks every host connection a netFS dialed on behalf of one
// guest invocation. It is the leak backstop described in the ADR: the runner
// defers CloseAll so that no host connection outlives the invocation, whether or
// not the guest closed its files. It is safe for concurrent use because a single
// invocation's guest may dial from several goroutines (its net/http transport).
type connRegistry struct {
	mu     sync.Mutex
	next   uint64
	conns  map[uint64]net.Conn
	logger *slog.Logger
}

func newConnRegistry(logger *slog.Logger) *connRegistry {
	if logger == nil {
		logger = slog.Default()
	}
	return &connRegistry{conns: make(map[uint64]net.Conn), logger: logger}
}

// add registers conn and returns the host-assigned id used to deregister it.
func (r *connRegistry) add(conn net.Conn) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.next
	r.next++
	r.conns[id] = conn
	return id
}

// remove deregisters id (if present) without closing it. It is used by the
// eager-close path, which closes the connection itself.
func (r *connRegistry) remove(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, id)
}

// closeAll closes every still-open connection and clears the registry. It runs
// (deferred by the runner) when the invocation returns, so a guest that forgot
// to close its connections does not leak host sockets. Closing connections the
// guest left open is reported as an informational message in neutral wording:
// letting the host clean up on exit is a legitimate choice for short-lived CLI
// workflows, not an error or a warning.
func (r *connRegistry) closeAll(ctx context.Context) {
	r.mu.Lock()
	leftOpen := r.conns
	r.conns = make(map[uint64]net.Conn)
	r.mu.Unlock()

	if len(leftOpen) == 0 {
		return
	}
	for _, conn := range leftOpen {
		_ = conn.Close()
	}
	r.logger.InfoContext(ctx, "closed connections still open when the plugin finished",
		slog.Int("count", len(leftOpen)))
}

// netFS is a host-provided filesystem that brokers outbound connections for a
// guest. Opening /<mount>/<host:port> makes the HOST dial the target (plain TCP
// or host-terminated TLS) and returns a file that presents to a Go-wasip1 guest
// as a stream socket. The open is gated HERE by the OutboundConnection privilege:
// the host builds the connection identity ({type: OutboundConnection, hostname,
// port, transportEncryption}) from the opened path and the proto, and refuses the
// open unless the plugin's grant identity is a subset of it. Gating at open (not
// at the call site) is what lets the check see the transport (tcp vs tls), which
// is only known from which mount the guest opened.
//
// The filesystem is deliberately not enumerable: a directory read returns empty.
// This is a decision, not an omission (see the ADR) -- enumeration would hand the
// guest a capability it does not need and expose other concurrent activity.
type netFS struct {
	experimentalsys.UnimplementedFS
	proto     netProto
	tlsConfig *tls.Config
	registry  *connRegistry
	enforcer  *privilege.Enforcer
	pluginID  string
}

// newNetFS builds a netFS for proto. tlsConfig is used only for protoTLS (it may
// be nil, in which case the host's default TLS settings apply); mTLS client
// certificates, when configured, come from here, never from the guest. enforcer
// (may be nil -> no checks) gates each open against the OutboundConnection
// privilege for the connection identity.
func newNetFS(proto netProto, tlsConfig *tls.Config, registry *connRegistry, enforcer *privilege.Enforcer, pluginID string) *netFS {
	return &netFS{proto: proto, tlsConfig: tlsConfig, registry: registry, enforcer: enforcer, pluginID: pluginID}
}

// transportEncryption returns the transportEncryption identity-attribute value
// for this filesystem's protocol.
func (fs *netFS) transportEncryption() string {
	if fs.proto == protoTLS {
		return privilege.TransportEncryptionTLS
	}
	return privilege.TransportEncryptionNone
}

// connectionIdentity builds the OutboundConnection identity for a dial target
// (host:port) under this filesystem's transport. A malformed target yields an
// identity carrying only what could be parsed; the privilege check then decides.
func (fs *netFS) connectionIdentity(target string) runtime.Identity {
	id := runtime.Identity{
		runtime.IdentityAttributeType:          string(privilege.OutboundConnection),
		privilege.AttributeTransportEncryption: fs.transportEncryption(),
	}
	if host, port, err := net.SplitHostPort(target); err == nil {
		id[runtime.IdentityAttributeHostname] = host
		id[runtime.IdentityAttributePort] = port
	} else {
		id[runtime.IdentityAttributeHostname] = target
	}
	return id
}

func (fs *netFS) OpenFile(path string, _ experimentalsys.Oflag, _ os.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	// The mount root must present as a (non-enumerable) directory: wazero opens
	// it during path resolution before opening a child.
	if path == "." || path == "" {
		return &netDirFile{}, 0
	}

	// Gate the open on the OutboundConnection privilege for this connection
	// identity (subset match: the plugin's grant identity must be a subset of
	// the connection identity). A denied open returns EACCES; the guest never
	// gets a socket.
	if fs.enforcer != nil {
		id := fs.connectionIdentity(path)
		ok, err := fs.enforcer.CheckCall(fs.pluginID, privilege.OutboundConnection, id.String())
		if err != nil || !ok {
			return nil, experimentalsys.EACCES
		}
	}

	// Each open dials a fresh connection; repeated opens of the same target are
	// independent connections (no dedup), matching ordinary socket semantics.
	conn, err := fs.dial(path)
	if err != nil {
		return nil, experimentalsys.UnwrapOSError(err)
	}
	id := fs.registry.add(conn)
	return &connFile{conn: conn, id: id, registry: fs.registry}, 0
}

func (fs *netFS) dial(target string) (net.Conn, error) {
	switch fs.proto {
	case protoTCP:
		return net.Dial("tcp", target)
	case protoTLS:
		return tls.Dial("tcp", target, fs.tlsConfig)
	default:
		return nil, errors.New("portable: unknown network protocol")
	}
}

// connFile presents a host net.Conn to a Go-wasip1 guest as a non-blocking
// stream socket. The non-blocking emulation (IsNonblock always true, deadline ->
// EAGAIN) is required for net/http to work over the fd; see the ADR's Go-wasip1
// workaround note and golang/go#84146.
type connFile struct {
	experimentalsys.UnimplementedFile
	conn     net.Conn
	id       uint64
	registry *connRegistry
	closed   bool
}

type connLike interface {
	experimentalsys.File
	Recvfrom(p []byte, flags int) (int, experimentalsys.Errno)
	Shutdown(how int) experimentalsys.Errno
}

var (
	_ connLike                     = (*connFile)(nil)
	_ experimentalsys.PollableFile = (*connFile)(nil)
)

func (f *connFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: os.ModeIrregular}, 0
}

func (f *connFile) IsDir() (bool, experimentalsys.Errno) { return false, 0 }

func (f *connFile) Read(buf []byte) (int, experimentalsys.Errno) {
	if len(buf) == 0 {
		return 0, 0
	}
	f.armDeadline()
	n, err := f.conn.Read(buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// Emulated non-blocking: no data within the quantum -> EAGAIN, so Go's
		// netFD parks this read and the runtime can run another goroutine.
		return 0, experimentalsys.EAGAIN
	}
	if err == io.EOF {
		return n, 0
	}
	return n, experimentalsys.UnwrapOSError(err)
}

func (f *connFile) Write(buf []byte) (int, experimentalsys.Errno) {
	f.armDeadline()
	n, err := f.conn.Write(buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, experimentalsys.EAGAIN
	}
	return n, experimentalsys.UnwrapOSError(err)
}

// armDeadline turns the blocking host net.Conn into an emulated non-blocking
// socket: a short deadline makes Read/Write time out (reported as EAGAIN)
// instead of parking the single-threaded wasm module.
func (f *connFile) armDeadline() {
	_ = f.conn.SetDeadline(time.Now().Add(netDialTimeoutQuantum))
}

func (f *connFile) Recvfrom(p []byte, flags int) (int, experimentalsys.Errno) {
	return 0, experimentalsys.ENOSYS
}

func (f *connFile) Shutdown(how int) experimentalsys.Errno {
	_ = how
	return experimentalsys.UnwrapOSError(f.conn.Close())
}

// Close is the eager-close path: closing the guest's connection file closes the
// underlying host connection immediately and deregisters it, so a well-behaved
// guest leaves nothing for the leak-backstop sweep to do. It is idempotent.
func (f *connFile) Close() experimentalsys.Errno {
	if f.closed {
		return 0
	}
	f.closed = true
	f.registry.remove(f.id)
	return experimentalsys.UnwrapOSError(f.conn.Close())
}

// IsNonblock always reports true. fd_fdstat_get_flags (which Go's F_GETFL reads)
// reports FD_NONBLOCK iff this returns true; reporting true unconditionally makes
// os.NewFile's HasNonblockFlag detection keep the fd pollable/non-blocking
// instead of reverting it to blocking (which deadlocks net/http). The
// deadline-based emulation above makes Read/Write actually behave non-blocking.
func (f *connFile) IsNonblock() bool { return true }

// SetNonblock is accepted but does not change behaviour: the connection is always
// treated as non-blocking (see IsNonblock). We clear any armed deadline so a
// subsequent Read/Write re-arms it cleanly.
func (f *connFile) SetNonblock(bool) experimentalsys.Errno {
	_ = f.conn.SetDeadline(time.Time{})
	return 0
}

func (f *connFile) Poll(experimentalsys.Pflag, int32) (bool, experimentalsys.Errno) {
	return true, 0
}

// netDirFile is the non-enumerable mount root. It presents as a directory so
// path resolution works, but a directory read yields nothing: the connection
// namespace is intentionally not listable (see the ADR).
type netDirFile struct {
	experimentalsys.UnimplementedFile
}

func (netDirFile) IsDir() (bool, experimentalsys.Errno) { return true, 0 }
func (netDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: os.ModeDir | 0o500}, 0
}

// Readdir returns no entries: open connections are deliberately not enumerable.
func (netDirFile) Readdir(int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	return nil, 0
}
func (netDirFile) Close() experimentalsys.Errno { return 0 }
