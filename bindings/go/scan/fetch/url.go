package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/scan"
)

// File fetches the document the URL of ref returns into the new file path, and checks
// it against the digest of the reference while it is written: a document with another
// digest fails with an error matching [ErrDigestMismatch], and the file is removed.
// The bound of [WithMaxBytes] applies. The credential of the reference, when it has
// one, is sent to the host of the URL only.
func (f *Fetcher) File(ctx context.Context, ref scan.Reference, path string) (err error) {
	if err := ref.Validate(); err != nil {
		return err
	}
	if ref.URL == "" {
		return fmt.Errorf("%s is no reference by URL", ref)
	}
	defer func() { err = f.fail(&ref, err) }()
	if ref.Credential != nil && ref.Credential.Expired(f.now()) {
		return ErrCredentialExpired
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.URL, nil)
	if err != nil {
		return err
	}
	if ref.Credential != nil {
		// The standard client drops the header when a redirect leaves the host.
		request.Header.Set("Authorization", "Bearer "+ref.Credential.BearerToken)
	}
	answer, err := f.client.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	switch answer.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: the server answered %d", ErrCredentialRefused, answer.StatusCode)
	default:
		return fmt.Errorf("the server answered %d", answer.StatusCode)
	}
	if limit := f.maxBytes; limit > 0 && answer.ContentLength > limit {
		return &TooLargeError{Limit: limit}
	}

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	name := filepath.Base(path)
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(name)
		}
	}()

	var content io.Reader = contextReader{ctx: ctx, reader: answer.Body}
	if f.maxBytes > 0 {
		content = io.LimitReader(content, f.maxBytes+1)
	}
	want := digest.Digest(ref.Digest)
	digester := want.Algorithm().Digester()
	written, err := blob.CopyReader(io.MultiWriter(file, digester.Hash()), content)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	switch got := digester.Digest(); {
	case f.maxBytes > 0 && written > f.maxBytes:
		return &TooLargeError{Limit: f.maxBytes}
	case got != want:
		return fmt.Errorf("%w: the document has digest %s", ErrDigestMismatch, got)
	}
	return nil
}
