package ocilayout

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/compression"
)

// ExtractOption configures [Extract].
type ExtractOption func(*extractOptions)

type extractOptions struct {
	maxBytes int64
}

// WithMaxBytes makes [Extract] fail with a [*TooLargeError] instead of unpacking more
// than n bytes of file content, which bounds what a compressed archive can expand to.
// Zero, the default, is no limit.
func WithMaxBytes(n int64) ExtractOption {
	return func(o *extractOptions) { o.maxBytes = n }
}

// TooLargeError is the error of an [Extract] whose archive holds more file content than
// [WithMaxBytes] allows.
type TooLargeError struct {
	// Limit is the number of bytes that was allowed.
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("archive unpacks to more than %d bytes", e.Limit)
}

// Extract unpacks the tar b into the directory dir, which is created when missing.
//
// A gzip-compressed tar is decompressed, whether its media type says so or its first
// bytes do. The tar is content from outside and is not trusted:
//
//   - An entry whose name is absolute or has a ".." element fails the extraction.
//   - Only directories and regular files are created. Symbolic links, hard links,
//     devices and every other kind of entry are skipped, so nothing in dir ever points
//     out of it.
//   - Files keep their permission bits, never more than 0755 and without setuid, setgid
//     and sticky bits. Owners and times are not restored.
//   - Every file is written through an [os.Root] of dir.
//
// Skipping links is harmless for an OCI layout, which has none. It changes an archive
// that is a file system tree: a path that is a symbolic or hard link in the archive
// does not exist in dir, and neither does anything the archive only reaches through
// such a link (for example /bin when it is a link to /usr/bin; /usr/bin itself is
// there). A tool run on dir does not see those paths.
//
// The size of the unpacked content is not limited unless [WithMaxBytes] says so; the
// file system holding dir is the bound otherwise. After an error dir holds what was
// unpacked until then: the caller removes it.
func Extract(ctx context.Context, b blob.ReadOnlyBlob, dir string, opts ...ExtractOption) (err error) {
	var o extractOptions
	for _, opt := range opts {
		opt(&o)
	}
	decompressed, err := compression.Decompress(b)
	if err != nil {
		return fmt.Errorf("extract tar: %w", err)
	}
	source, err := decompressed.ReadCloser()
	if err != nil {
		return fmt.Errorf("extract tar: %w", err)
	}
	defer func() { err = errors.Join(err, source.Close()) }()

	var stream io.Reader = bufio.NewReaderSize(source, blob.DefaultArchiveBlobBufferSize)
	// Not every producer names the compression in the media type.
	if magic, _ := stream.(*bufio.Reader).Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		unzipped, err := gzip.NewReader(stream)
		if err != nil {
			return fmt.Errorf("extract tar: %w", err)
		}
		defer func() { err = errors.Join(err, unzipped.Close()) }()
		stream = unzipped
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("extract tar: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("extract tar: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()

	var unpacked int64
	entries := tar.NewReader(contextReader{ctx: ctx, reader: stream})
	for {
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("extract tar: %w", err)
		}
		name, err := localName(header.Name)
		if err != nil {
			return fmt.Errorf("extract tar: %w", err)
		}
		if name == "." {
			continue
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o700|permissions(header))
		case tar.TypeReg:
			// The reader yields exactly header.Size bytes for the entry, so the limit is
			// checked before anything of the entry is written.
			if unpacked += header.Size; o.maxBytes > 0 && unpacked > o.maxBytes {
				return fmt.Errorf("extract tar entry %q: %w", header.Name, &TooLargeError{Limit: o.maxBytes})
			}
			err = extractFile(root, name, 0o600|permissions(header), entries)
		default:
			// Links and special files: see the function comment.
			continue
		}
		if err != nil {
			return fmt.Errorf("extract tar entry %q: %w", header.Name, err)
		}
	}
}

// localName returns the path of a tar entry below the extraction directory, in the
// form of the operating system. It fails for a name that could lead out of it.
func localName(name string) (string, error) {
	if name == "" {
		return "", errors.New("entry without a name")
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("entry %q has an absolute name", name)
	}
	for element := range strings.SplitSeq(name, "/") {
		if element == ".." {
			return "", fmt.Errorf("entry %q leaves the archive", name)
		}
	}
	local := filepath.FromSlash(path.Clean(name))
	// What "absolute" and "leaving" mean beyond that depends on the operating system
	// (drive letters, backslashes, reserved names).
	if local != "." && !filepath.IsLocal(local) {
		return "", fmt.Errorf("entry %q has a name that is not local", name)
	}
	return local, nil
}

// permissions returns the permission bits an entry is created with.
func permissions(header *tar.Header) fs.FileMode {
	return header.FileInfo().Mode().Perm() & 0o755
}

func extractFile(root *os.Root, name string, mode fs.FileMode, content io.Reader) (err error) {
	// A tar need not list the directories of its files.
	if parent := filepath.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	_, err = blob.CopyReader(file, content)
	return err
}

// contextReader fails once its context is done, so that a long extraction ends with it.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
