package portable

import (
	"bytes"
	"io"
	"os"
	"sync"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// credentialsFS is a memory-only host-provided filesystem for the credential
// cases that genuinely require the guest to see a credential -- chiefly the
// credential-provider contracts, where the plugin IS the source of a credential.
// It serves exactly two synthetic files under its mount:
//
//   - input  (read-only): the host-resolved credential the guest was given. It
//     is present only when the host supplied one (a plugin that needs no input
//     credential is given an empty input).
//   - output (write-only): a credential the guest produces, which the host folds
//     back into its credential graph after the call.
//
// Nothing is written to disk; both files are backed by in-memory buffers the
// host owns, and they exist only for the duration of the call. The mount is
// gated by the ocm:use-credential privilege at the call site (the runner).
type credentialsFS struct {
	experimentalsys.UnimplementedFS
	input []byte
	out   *syncBuffer
}

// newCredentialsFS builds a credentials FS seeded with the host-resolved input
// credential (which may be empty) and an empty output buffer. The bytes the
// guest writes to output are readable via output() after the call.
func newCredentialsFS(input []byte) *credentialsFS {
	return &credentialsFS{input: input, out: &syncBuffer{}}
}

// output returns what the guest wrote to the output credential file.
func (f *credentialsFS) output() []byte { return f.out.Bytes() }

func (f *credentialsFS) OpenFile(path string, _ experimentalsys.Oflag, _ os.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	switch path {
	case ".", "":
		return &credDirFile{}, 0
	case credentialInputFile:
		return &credReadFile{r: bytes.NewReader(f.input)}, 0
	case credentialOutputFile:
		return &credWriteFile{w: f.out}, 0
	default:
		return nil, experimentalsys.ENOENT
	}
}

// credReadFile is a read-only in-memory file; Read delegates to a bytes.Reader.
type credReadFile struct {
	experimentalsys.UnimplementedFile
	r io.Reader
}

func (f *credReadFile) Read(buf []byte) (int, experimentalsys.Errno) {
	n, err := f.r.Read(buf)
	if err == io.EOF {
		return n, 0 // wazero treats 0,0 after data as EOF on the next read
	}
	return n, experimentalsys.UnwrapOSError(err)
}
func (f *credReadFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: 0o400}, 0
}
func (f *credReadFile) Close() experimentalsys.Errno { return 0 }

// credWriteFile is a write-only in-memory file; Write delegates to a buffer.
type credWriteFile struct {
	experimentalsys.UnimplementedFile
	w io.Writer
}

func (f *credWriteFile) Write(buf []byte) (int, experimentalsys.Errno) {
	n, err := f.w.Write(buf)
	return n, experimentalsys.UnwrapOSError(err)
}
func (f *credWriteFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: 0o200}, 0
}
func (f *credWriteFile) Close() experimentalsys.Errno { return 0 }

// syncBuffer is a tiny concurrency-safe byte buffer: the host may read the
// accumulated output while the guest is still writing.
type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}
func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, len(b.buf))
	copy(out, b.buf)
	return out
}

// credDirFile is the credentials-FS mount root. wazero opens the mount root
// during path resolution before opening a child, so the FS must present a
// directory here.
type credDirFile struct {
	experimentalsys.UnimplementedFile
}

func (credDirFile) IsDir() (bool, experimentalsys.Errno) { return true, 0 }
func (credDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: os.ModeDir | 0o500}, 0
}
func (credDirFile) Close() experimentalsys.Errno { return 0 }
