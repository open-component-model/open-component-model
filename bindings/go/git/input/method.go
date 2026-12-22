// Package input implements the constructor input method for Git repositories.
// It archives a repository snapshot as a local blob in the component version.
package input

import (
	"context"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/ssh"

	"ocm.software/open-component-model/bindings/go/blob/verified"
	"ocm.software/open-component-model/bindings/go/constructor"
	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	"ocm.software/open-component-model/bindings/go/git/internal/download"
	gitcreds "ocm.software/open-component-model/bindings/go/git/spec/credentials"
	credsv1 "ocm.software/open-component-model/bindings/go/git/spec/credentials/v1"
	gitidentity "ocm.software/open-component-model/bindings/go/git/spec/identity"
	identityv1 "ocm.software/open-component-model/bindings/go/git/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/git/spec/input"
	v1 "ocm.software/open-component-model/bindings/go/git/spec/input/v1"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var _ constructor.ResourceInputMethod = (*InputMethod)(nil)

// InputMethod implements the [constructor.ResourceInputMethod] interface for Git inputs.
type InputMethod struct {
	// TempFolder holds temporary Git storage while a snapshot is archived. When empty,
	// the OS temporary directory is used. The archive itself is never stored.
	TempFolder string
	// HTTPConfig configures the HTTP client that serves http(s) repositories.
	// Nil uses the shared client's defaults.
	HTTPConfig *httpv1alpha1.Config
	// MaxArchiveSize caps compressed output, not the preceding clone or fetch.
	// Nil uses the download package default, which is unlimited. Non-positive
	// values disable the limit; output is streamed to disk.
	MaxArchiveSize *int64
	// HostKeyCallback overrides SSH host key verification. If nil, verification
	// uses the user's known_hosts.
	HostKeyCallback ssh.HostKeyCallback
}

func (i *InputMethod) GetInputMethodScheme() *runtime.Scheme {
	return input.Scheme
}

// GetResourceCredentialConsumerIdentity uses the same identity as Git access,
// so repository credentials resolve for both access and input.
func (i *InputMethod) GetResourceCredentialConsumerIdentity(_ context.Context, resource *constructorruntime.Resource) (runtime.Identity, error) {
	spec, err := i.convertInput(resource)
	if err != nil {
		return nil, err
	}
	access, err := spec.ToAccess()
	if err != nil {
		return nil, err
	}

	return identityv1.IdentityFromURL(access.Repository)
}

// ProcessResource returns the selected repository snapshot as a gzip-compressed tar.
// The repository is fetched once and kept until the first read of the archive is closed
// or ctx ends (see download.Blob); the archive itself is never stored.
func (i *InputMethod) ProcessResource(ctx context.Context, resource *constructorruntime.Resource, credentials runtime.Typed) (*constructor.ResourceInputMethodResult, error) {
	spec, err := i.convertInput(resource)
	if err != nil {
		return nil, err
	}

	var creds runtime.Typed
	if credentials != nil {
		creds, err = credsv1.ConvertCredentials(credentials)
		if err != nil {
			return nil, err
		}
	}

	opts := download.Options{
		TempDir:         i.TempFolder,
		MaxArchiveSize:  download.DefaultMaxArchiveSize,
		HostKeyCallback: i.HostKeyCallback,
		// A Git input archives a local repository into a local blob, so it may read one.
		AllowLocal: true,
	}
	if i.MaxArchiveSize != nil {
		opts.MaxArchiveSize = *i.MaxArchiveSize
	}
	if i.HTTPConfig != nil {
		opts.HTTPClient = httpclient.New(httpclient.WithConfig(i.HTTPConfig))
	}

	access, err := spec.ToAccess()
	if err != nil {
		return nil, fmt.Errorf("invalid git input spec: %w", err)
	}
	// The snapshot is fetched once and hashed to record digest and size. The first read
	// archives the kept clone again and removes it on close; later reads fetch the pinned
	// commit. Every read is verified against digest and size.
	clone, err := download.Fetch(ctx, access, creds, opts)
	if err != nil {
		return nil, fmt.Errorf("error downloading git input: %w", err)
	}
	counter := &countingWriter{}
	archiveDigest, err := clone.Archive(ctx, counter)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("error downloading git input: %w", err), clone.Remove(ctx))
	}
	pinned := *access
	pinned.Commit = clone.Commit
	archive := verified.New(download.NewBlobFromClone(ctx, clone, &pinned, creds, opts), verified.Metadata{Digest: archiveDigest, Size: counter.n})

	return &constructor.ResourceInputMethodResult{ProcessedBlobData: archive}, nil
}

// countingWriter discards what is written to it and counts it.
type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

var _ io.Writer = (*countingWriter)(nil)

func (i *InputMethod) convertInput(resource *constructorruntime.Resource) (*v1.Git, error) {
	if resource == nil {
		return nil, fmt.Errorf("resource is required")
	}
	if resource.Input == nil {
		return nil, fmt.Errorf("resource input is required")
	}

	spec := &v1.Git{}
	if err := i.GetInputMethodScheme().Convert(resource.Input, spec); err != nil {
		return nil, fmt.Errorf("error converting resource input spec: %w", err)
	}
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("invalid git input spec: %w", err)
	}

	return spec, nil
}

func (i *InputMethod) GetCredentialTypeScheme() *runtime.Scheme {
	return gitcreds.Scheme
}

// GetConsumerIdentityTypeScheme returns the consumer identity types this input method
// resolves credentials for (Git/v1 and its unversioned alias).
func (i *InputMethod) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return gitidentity.Scheme
}
