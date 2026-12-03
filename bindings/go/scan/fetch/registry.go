package fetch

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

const (
	mediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"

	// maxIndexDepth is how deep image indexes may be nested below the reference.
	maxIndexDepth = 3
)

// manifestTypes is what a registry is asked to answer a manifest request with.
var manifestTypes = strings.Join([]string{
	ociImageSpecV1.MediaTypeImageIndex, mediaTypeDockerManifestList,
	ociImageSpecV1.MediaTypeImageManifest, mediaTypeDockerManifest,
}, ", ")

// Fetched says what a fetch of an OCI artifact came to.
type Fetched struct {
	// Root is the descriptor of what the reference names: an image index or an image
	// manifest.
	Root ociImageSpecV1.Descriptor
	// Bytes is how much was downloaded.
	Bytes int64
	// LayerBytes is the size of the layers the images of the artifact name, each
	// distinct layer counted once, whether they were downloaded or not.
	LayerBytes int64
}

// Layout fetches the OCI artifact ref names into an OCI image layout in the directory
// dir, which is created: the manifest or index with the digest of the reference, every
// manifest below an index, and the config and the layers of every manifest. That is
// every platform of the artifact, and its attestation manifests, as a layout holds them
// that a scanner is sent.
//
// Everything is checked against the digest and the size it is named by while it is
// written. Layers that several images share are fetched once. The sizes the manifests
// name are added up before the first layer is asked for, so that an artifact beyond the
// bound of [WithMaxBytes] fails without being downloaded.
//
// After an error dir holds what was fetched until then; the caller removes it.
func (f *Fetcher) Layout(ctx context.Context, ref scan.Reference, dir string) (Fetched, error) {
	artifact, err := f.Open(ctx, ref, dir)
	if err != nil {
		return Fetched{}, err
	}
	err = artifact.Fetch(ctx, artifact.Layers()...)
	if err = errors.Join(err, artifact.Close()); err != nil {
		return Fetched{}, err
	}
	return Fetched{Root: artifact.Root(), Bytes: artifact.Bytes(), LayerBytes: artifact.LayerBytes()}, nil
}

// Artifact is an OCI artifact that is being fetched into an OCI image layout: what
// [Fetcher.Open] returns. The layout holds its index, its manifests and its configs,
// which is enough to know its images (ocilayout.Images reads them) and their layers;
// the layers themselves are fetched with [Artifact.Fetch], all of them or those a
// driver does not have already. An Artifact is not safe for concurrent use.
type Artifact struct {
	fetcher *Fetcher
	ref     scan.Reference
	session *session
	writer  *ocilayout.Writer

	root ociImageSpecV1.Descriptor
	// seen are the blobs the manifests name that are counted already.
	seen map[digest.Digest]struct{}
	// layers are the layers of the manifests, each once, in the order they were met.
	layers     []ociImageSpecV1.Descriptor
	layerBytes int64
	// bytes is what was downloaded.
	bytes int64
}

// Open fetches the manifests of the OCI artifact ref names into a new OCI image layout
// in the directory dir: the manifest or index with the digest of the reference, every
// manifest below an index, and the config of every manifest, each checked against the
// digest and the size it is named by. No layer is fetched.
//
// The caller closes the artifact. After an error dir holds what was fetched until
// then; the caller removes it.
func (f *Fetcher) Open(ctx context.Context, ref scan.Reference, dir string) (*Artifact, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	if ref.OCI == "" {
		return nil, fmt.Errorf("%s is no OCI reference", ref)
	}
	registry, repository, named, err := scan.SplitOCIReference(ref.OCI)
	if err != nil {
		return nil, err
	}
	if ref.Credential != nil && ref.Credential.Expired(f.now()) {
		return nil, f.fail(&ref, ErrCredentialExpired)
	}
	writer, err := ocilayout.Create(dir)
	if err != nil {
		return nil, f.fail(&ref, err)
	}
	artifact := &Artifact{
		fetcher: f, ref: ref, writer: writer,
		session: f.session(registry, repository, ref.Credential),
		seen:    make(map[digest.Digest]struct{}),
	}
	if err := artifact.open(ctx, digest.Digest(named)); err != nil {
		return nil, f.fail(&ref, errors.Join(err, writer.Close()))
	}
	return artifact, nil
}

// Close releases the layout. What was fetched stays.
func (a *Artifact) Close() error {
	return a.writer.Close()
}

// Root returns the descriptor of what the reference names: an image index or an image
// manifest.
func (a *Artifact) Root() ociImageSpecV1.Descriptor {
	return a.root
}

// Layers returns the layers the manifests of the artifact name, each distinct layer
// once, in the order of the manifests. The caller owns the slice.
func (a *Artifact) Layers() []ociImageSpecV1.Descriptor {
	return slices.Clone(a.layers)
}

// LayerBytes returns the size of the layers of [Artifact.Layers] together.
func (a *Artifact) LayerBytes() int64 {
	return a.layerBytes
}

// Bytes returns how much was downloaded so far.
func (a *Artifact) Bytes() int64 {
	return a.bytes
}

// Fetch downloads layers of the artifact into its layout, each checked against the
// digest and the size its manifest names. A layer the layout holds already is not
// fetched again; a descriptor that is no layer of the artifact is an error.
//
// The sizes are added up first: when the artifact would have downloaded more than the
// bound of [WithMaxBytes] with them, nothing is asked for and the error is a
// [*TooLargeError].
func (a *Artifact) Fetch(ctx context.Context, layers ...ociImageSpecV1.Descriptor) error {
	planned := a.bytes
	for _, layer := range layers {
		at := slices.IndexFunc(a.layers, func(known ociImageSpecV1.Descriptor) bool { return known.Digest == layer.Digest })
		if at < 0 {
			return fmt.Errorf("fetch %s: %s is no layer of the artifact", a.ref, layer.Digest)
		}
		if !a.writer.Has(layer.Digest) {
			planned += a.layers[at].Size
		}
	}
	if limit := a.fetcher.maxBytes; limit > 0 && planned > limit {
		return a.fetcher.fail(&a.ref, &TooLargeError{Limit: limit})
	}
	for _, layer := range layers {
		at := slices.IndexFunc(a.layers, func(known ociImageSpecV1.Descriptor) bool { return known.Digest == layer.Digest })
		if err := a.blob(ctx, a.layers[at]); err != nil {
			return a.fetcher.fail(&a.ref, err)
		}
	}
	return nil
}

func (a *Artifact) open(ctx context.Context, root digest.Digest) error {
	desc, err := a.rootManifest(ctx, root)
	if err != nil {
		return err
	}
	a.root = desc
	if err := a.walk(ctx, desc, 0); err != nil {
		return err
	}
	return a.writer.SetRoot(desc)
}

// rootManifest fetches the manifest the reference names. Its size and its media type
// are not known before it is read; its digest is.
func (a *Artifact) rootManifest(ctx context.Context, root digest.Digest) (ociImageSpecV1.Descriptor, error) {
	answer, err := a.session.get(ctx, "manifests", root.String(), manifestTypes)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	defer answer.Body.Close()
	data, err := io.ReadAll(io.LimitReader(answer.Body, ocilayout.MaxDocumentSize+1))
	if err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("read manifest %s: %w", root, err)
	}
	if len(data) > ocilayout.MaxDocumentSize {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("manifest %s is larger than %d bytes", root, ocilayout.MaxDocumentSize)
	}
	var document struct {
		MediaType string           `json:"mediaType"`
		Manifests []jsontext.Value `json:"manifests"`
	}
	// A document that cannot be read is found out by its digest below.
	_ = json.Unmarshal(data, &document)
	mediaType := document.MediaType
	if mediaType == "" {
		mediaType, _, _ = strings.Cut(answer.Header.Get("Content-Type"), ";")
	}
	if mediaType == "" && len(document.Manifests) > 0 {
		// An index need not name its media type; what lists manifests is one.
		mediaType = ociImageSpecV1.MediaTypeImageIndex
	}
	desc := ociImageSpecV1.Descriptor{MediaType: strings.TrimSpace(mediaType), Digest: root, Size: int64(len(data))}
	if err := a.write(desc, bytes.NewReader(data)); err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	a.seen[desc.Digest] = struct{}{}
	return desc, nil
}

// walk reads the manifest desc, which the layout holds, and fetches the manifests and
// configs below it. The layers it names are noted.
func (a *Artifact) walk(ctx context.Context, desc ociImageSpecV1.Descriptor, depth int) error {
	if ocilayout.IsIndex(desc) {
		if depth >= maxIndexDepth {
			return fmt.Errorf("image index %s is nested more than %d deep", desc.Digest, maxIndexDepth)
		}
		var index ociImageSpecV1.Index
		if err := a.writer.Document(desc.Digest, &index); err != nil {
			return fmt.Errorf("read image index %s: %w", desc.Digest, err)
		}
		for _, entry := range index.Manifests {
			if err := a.named(desc, entry, ocilayout.MaxDocumentSize); err != nil {
				return err
			}
			if _, ok := a.seen[entry.Digest]; ok {
				continue
			}
			a.seen[entry.Digest] = struct{}{}
			if err := a.fetch(ctx, "manifests", entry, manifestTypes); err != nil {
				return err
			}
			if err := a.walk(ctx, entry, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	var manifest ociImageSpecV1.Manifest
	if err := a.writer.Document(desc.Digest, &manifest); err != nil {
		return fmt.Errorf("read manifest %s: %w", desc.Digest, err)
	}
	if config := manifest.Config; config.Digest != "" {
		if err := a.named(desc, config, ocilayout.MaxDocumentSize); err != nil {
			return err
		}
		if _, ok := a.seen[config.Digest]; !ok {
			a.seen[config.Digest] = struct{}{}
			if err := a.fetch(ctx, "blobs", config, ""); err != nil {
				return err
			}
		}
	}
	for _, layer := range manifest.Layers {
		if err := a.named(desc, layer, 0); err != nil {
			return err
		}
		if _, ok := a.seen[layer.Digest]; ok {
			continue
		}
		a.seen[layer.Digest] = struct{}{}
		a.layers = append(a.layers, layer)
		a.layerBytes += layer.Size
	}
	return nil
}

// named checks a descriptor a manifest names before anything is made of it: its digest
// becomes a path, its size a number of bytes to read. limit bounds the size, zero does
// not.
func (a *Artifact) named(manifest, desc ociImageSpecV1.Descriptor, limit int64) error {
	if err := desc.Digest.Validate(); err != nil {
		return fmt.Errorf("manifest %s names digest %q: %w", manifest.Digest, desc.Digest, err)
	}
	if desc.Size < 0 || (limit > 0 && desc.Size > limit) {
		return fmt.Errorf("manifest %s names %s with %d bytes, which is not read", manifest.Digest, desc.Digest, desc.Size)
	}
	return nil
}

// fetch downloads a manifest or a config that a descriptor names into the layout.
func (a *Artifact) fetch(ctx context.Context, kind string, desc ociImageSpecV1.Descriptor, accept string) error {
	if limit := a.fetcher.maxBytes; limit > 0 && a.bytes+desc.Size > limit {
		return &TooLargeError{Limit: limit}
	}
	if a.writer.Has(desc.Digest) {
		return nil
	}
	answer, err := a.session.get(ctx, kind, desc.Digest.String(), accept)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	return a.write(desc, contextReader{ctx: ctx, reader: answer.Body})
}

// blob downloads a layer into the layout.
func (a *Artifact) blob(ctx context.Context, desc ociImageSpecV1.Descriptor) error {
	return a.fetch(ctx, "blobs", desc, "")
}

// write stores content in the layout, checked against the descriptor.
func (a *Artifact) write(desc ociImageSpecV1.Descriptor, content io.Reader) error {
	had := a.writer.Has(desc.Digest)
	err := a.writer.WriteBlob(desc, content)
	var mismatch *ocilayout.MismatchError
	switch {
	case errors.As(err, &mismatch):
		return fmt.Errorf("%w: %w", ErrDigestMismatch, err)
	case err != nil:
		return err
	}
	if !had {
		a.bytes += desc.Size
	}
	return nil
}

// session is the conversation of one fetch with one repository of a registry: where
// requests go and what they authenticate with.
type session struct {
	client     *http.Client
	base       string // scheme://registry/v2/repository
	host       string
	repository string
	plainHTTP  bool
	credential *scan.Credential

	mu sync.Mutex
	// anonymous is the token the token service of the registry handed out to nobody
	// in particular, for a fetch without credential.
	anonymous string
}

func (f *Fetcher) session(registry, repository string, credential *scan.Credential) *session {
	scheme, plain := "https", f.plainHTTP(registry)
	if plain {
		scheme = "http"
	}
	return &session{
		client: f.client, host: registry, repository: repository, plainHTTP: plain, credential: credential,
		base: scheme + "://" + registry + "/v2/" + repository,
	}
}

// get asks the registry for a manifest or a blob and returns its answer when that is
// the content. The caller closes its body.
func (s *session) get(ctx context.Context, kind, name, accept string) (*http.Response, error) {
	answer, err := s.send(ctx, kind, name, accept)
	if err != nil {
		return nil, err
	}
	if answer.StatusCode == http.StatusUnauthorized && s.credential == nil {
		// A registry that hands out tokens to anybody: asked once, then again.
		challenge := ParseChallenge(answer.Header)
		drain(answer)
		if !challenge.Bearer {
			return nil, fmt.Errorf("%w: the registry wants a credential for %s %s and the reference has none", ErrCredentialRefused, kind, name)
		}
		token, err := RequestToken(ctx, s.client, TokenRequest{Challenge: challenge, Scope: PullScope(s.repository), PlainHTTP: s.plainHTTP})
		if err != nil {
			return nil, fmt.Errorf("%w: the registry wants a token for %s %s, and none is handed out without credential: %w", ErrCredentialRefused, kind, name, err)
		}
		s.mu.Lock()
		s.anonymous = token.Value
		s.mu.Unlock()
		if answer, err = s.send(ctx, kind, name, accept); err != nil {
			return nil, err
		}
	}
	switch answer.StatusCode {
	case http.StatusOK:
		return answer, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		drain(answer)
		return nil, fmt.Errorf("%w: the registry answered %d to %s %s", ErrCredentialRefused, answer.StatusCode, kind, name)
	default:
		drain(answer)
		return nil, fmt.Errorf("the registry answered %d to %s %s", answer.StatusCode, kind, name)
	}
}

func (s *session) send(ctx context.Context, kind, name, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/"+kind+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	s.mu.Lock()
	token := s.anonymous
	s.mu.Unlock()
	if s.credential != nil {
		token = s.credential.BearerToken
	}
	if token != "" {
		// The standard client drops the header when a redirect leaves the host.
		request.Header.Set("Authorization", "Bearer "+token)
	}
	answer, err := s.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("ask the registry for %s %s: %w", kind, name, err)
	}
	return answer, nil
}

// drain reads what is left of a small answer so that its connection can be used again.
func drain(answer *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(answer.Body, 64<<10))
	_ = answer.Body.Close()
}

// contextReader fails once its context is done, so that a long download ends with it.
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
