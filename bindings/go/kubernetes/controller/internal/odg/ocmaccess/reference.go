package ocmaccess

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/download"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocicredentialsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	wgetaccess "ocm.software/open-component-model/bindings/go/wget/spec/access"
	wgetv1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
)

// MaxReferenceTokenLifetime is the longest a token may be valid that a scanner is
// handed with a reference. A registry whose tokens live longer is treated like one
// that only knows static credentials: its content is handed over instead.
const MaxReferenceTokenLifetime = time.Hour

// referenceUserAgent is the User-Agent of the requests that find out whether a
// reference can be handed out.
const referenceUserAgent = "ocm-odg"

// Why a scanner is not told where content is and is handed the content instead: the
// Reason of a NoReferenceError, and the value the service counts fallbacks by.
const (
	// ReasonAccess: the content is not kept at a place a scanner can fetch it from by
	// digest: it is stored with its component version, or its access is of a type a
	// reference cannot name.
	ReasonAccess = "access"
	// ReasonDigest: the digest the content would be fetched by is not known, or is not
	// the digest of the artifact the scan is about: the image is named by a tag and its
	// component version records no digest of its manifest, or the artifact is
	// identified by the hash of its content as it was downloaded, which is no digest a
	// registry serves a manifest by.
	ReasonDigest = "digest"
	// ReasonNotAllowed: the tenant of the usage may not read the place.
	ReasonNotAllowed = "not_allowed"
	// ReasonStaticLogin: the place takes nothing but the login of the service itself,
	// which is never handed to a scanner.
	ReasonStaticLogin = "static_credentials"
	// ReasonToken: the registry issued a token that cannot be shown to be short-lived
	// and limited to pulling the repository.
	ReasonToken = "token"
	// ReasonRegistry: the registry or its token service could not be asked, or
	// answered with something that is neither the content nor a way to a token.
	ReasonRegistry = "registry"
)

// ErrNoReference is matched by the error of [Client.Reference] when a scanner cannot
// be told where the content of a resource is and has to be handed the content. It is
// not a failure: the error is a [*NoReferenceError] that says why.
var ErrNoReference = errors.New("the content is handed over, not fetched by reference")

// NoReferenceError says why the content of a resource is handed to a scanner instead of
// being fetched by it. It never names a credential.
type NoReferenceError struct {
	// Reason is one of the Reason constants.
	Reason string
	// Detail says what was found.
	Detail string
	// Err is the cause, when there is one.
	Err error
}

func (e *NoReferenceError) Error() string {
	text := ErrNoReference.Error() + " (" + e.Reason + "): " + e.Detail
	if e.Err != nil {
		text += ": " + e.Err.Error()
	}
	return text
}

// Unwrap returns the cause.
func (e *NoReferenceError) Unwrap() error { return e.Err }

// Is makes the error match ErrNoReference.
func (e *NoReferenceError) Is(target error) bool { return target == ErrNoReference }

func noReference(reason, detail string, err error) error {
	return &NoReferenceError{Reason: reason, Detail: detail, Err: err}
}

// registryHTTP is the HTTP side of the client: the configuration and the client the
// requests to registries and token services are sent with, built on first use.
type registryHTTP struct {
	once   sync.Once
	config *httpv1alpha1.Config
	client *http.Client
	err    error
}

func (c *Client) registryHTTP() (*httpv1alpha1.Config, *http.Client, error) {
	h := &c.http
	h.once.Do(func() {
		if h.config, h.err = httpv1alpha1.ResolveHTTPConfig(c.config); h.err != nil {
			return
		}
		// The client of the service for a registry: its TLS trust and timeouts, and no
		// retries of its own. A registry that is busy leaves the content to be handed
		// over, which the task then retries.
		h.client = ocmhttp.NewClient(h.config)
	})
	return h.config, h.client, h.err
}

// Reference returns where a scanner can fetch the content of a resource of a component
// version from by itself, as the part of a reference target: an OCI reference by
// digest for an image, with the credential the scanner is handed for it, or a URL with
// the digest of its content. desc is the descriptor of the component version as
// Descriptor or Closure returned it for the same repository specification, res one of
// its resources, and artifact the digest of the artifact the scan is about and its
// findings are stored for. Nothing of the content is downloaded.
//
// A reference is returned only when all of this holds, and the error is a
// [*NoReferenceError] (matching [ErrNoReference]) with the reason otherwise:
//
//   - The access of the resource names a place by itself: an OCI image by an absolute
//     reference, or a wget access that is a plain GET of an https URL. Content that is
//     stored with its component version is handed over ([ReasonAccess]).
//   - The digest the content is fetched by is known, and it is the digest of the
//     artifact: the digest of the image manifest from the reference of the access or
//     from the digest the component version records for the resource
//     (ociArtifactDigest/v1), the hash of the document for a URL (genericBlobDigest/v1).
//     An artifact is identified by the digest its component version records, whatever
//     that digest is of, and without one by the SHA-256 of its content as it was
//     downloaded (for an image: of a tar archive). A scanner that fetches verifies
//     what it fetched against the digest of the reference, so what it scanned is the
//     artifact only when the two are the same digest; a reference is given in no other
//     case, before anything is asked of a registry ([ReasonDigest]).
//   - The tenant the client reads for may read the place: the check of every download
//     ([ReasonNotAllowed]; see For).
//   - What the scanner would authenticate with is no login. Without credentials for
//     the place the scanner gets none and reads it as anybody does. With credentials
//     for an OCI registry the registry is asked for the manifest without them: when it
//     answers, the repository is public and the scanner gets no credential; when it
//     names a token service, the credentials are exchanged there for a token for
//     pulling this repository; when it wants the credentials themselves with every
//     request, or the credentials are a static token, or the place is a URL, the
//     content is handed over ([ReasonStaticLogin]).
//   - The token can be shown to be what a scanner may hold: a JSON Web Token whose
//     claims allow pulling this repository and nothing else, and that expires within
//     [MaxReferenceTokenLifetime]. Anything else, an opaque token in particular, is not
//     handed out ([ReasonToken]), and neither is a token the registry then does not
//     take for the manifest.
//
// A registry that cannot be asked gives no reference either ([ReasonRegistry]): the
// download of the content then says what is wrong with it. The credentials of the
// service appear in no error and no log of this method, and nowhere in what it
// returns.
func (c *Client) Reference(ctx context.Context, repositorySpecification []byte, desc *descriptor.Descriptor, res *descriptor.Resource, artifact string) (scan.Part, error) {
	if desc == nil || res == nil {
		return scan.Part{}, errors.New("ocm access: a descriptor and a resource are required")
	}
	if res.Access == nil || res.Access.GetType().IsEmpty() {
		return scan.Part{}, noReference(ReasonAccess, "the resource has no access", nil)
	}
	accessType := res.Access.GetType()
	switch {
	case localBlobs.IsRegistered(accessType), ociaccess.IsRelativeOCIReference(res.Access):
		return scan.Part{}, noReference(ReasonAccess, "the content is stored with its component version", nil)
	case !ociaccess.Scheme.IsRegistered(accessType) && !wgetaccess.Scheme.IsRegistered(accessType):
		return scan.Part{}, noReference(ReasonAccess, fmt.Sprintf("content of access type %s is not fetched by reference", accessType), nil)
	}
	typed, err := concrete(res.Access)
	if err != nil {
		return scan.Part{}, noReference(ReasonAccess, "the access cannot be read", err)
	}

	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return scan.Part{}, err
	}
	if err := c.permitResource(ctx, resolver, desc, res); err != nil {
		if errors.Is(err, ErrNotAllowed) {
			return scan.Part{}, noReference(ReasonNotAllowed, "the tenant may not read where the content is", err)
		}
		return scan.Part{}, err
	}

	switch access := typed.(type) {
	case *ociaccessv1.OCIImage:
		return c.imageReference(ctx, res, access, artifact)
	case *wgetv1.Wget:
		return c.urlReference(ctx, res, access, artifact)
	default:
		return scan.Part{}, noReference(ReasonAccess, fmt.Sprintf("content of access type %s is not fetched by reference", accessType), nil)
	}
}

// urlReference is the reference to the content of a wget access: its URL and the
// SHA-256 the component version records for the document.
func (c *Client) urlReference(ctx context.Context, res *descriptor.Resource, access *wgetv1.Wget, artifact string) (scan.Part, error) {
	if (access.Verb != "" && !strings.EqualFold(access.Verb, http.MethodGet)) || len(access.Header) > 0 || len(access.Body) > 0 || access.NoRedirect {
		return scan.Part{}, noReference(ReasonAccess, "the access asks for more than a plain GET of its URL", nil)
	}
	parsed, err := url.Parse(access.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return scan.Part{}, noReference(ReasonAccess, "the URL of the access is no https URL without user information", nil)
	}
	if res.Digest == nil || res.Digest.NormalisationAlgorithm != descriptor.GenericBlobDigestV1 || scan.DigestString(res.Digest) == "" {
		return scan.Part{}, noReference(ReasonDigest, "the component version records no digest of the document", nil)
	}
	if err := sameArtifact(scan.DigestString(res.Digest), artifact); err != nil {
		return scan.Part{}, err
	}
	credentials, err := download.ResolveCredentials(ctx, c.plugins, res, c.credentials)
	if err != nil {
		return scan.Part{}, err
	}
	if credentials != nil {
		return scan.Part{}, noReference(ReasonStaticLogin, "the service reads the URL with a login of its own", nil)
	}
	reference := &scan.Reference{URL: access.URL, Digest: scan.DigestString(res.Digest)}
	if err := reference.Validate(); err != nil {
		return scan.Part{}, noReference(ReasonDigest, "the digest of the document is none a reference names content by", err)
	}
	return scan.Part{MediaType: access.MediaType, Reference: reference}, nil
}

// imageReference is the reference to an OCI image: its repository and the digest of
// its manifest, with what a scanner may authenticate with.
func (c *Client) imageReference(ctx context.Context, res *descriptor.Resource, access *ociaccessv1.OCIImage, artifact string) (scan.Part, error) {
	ref, err := looseref.ParseReference(access.ImageReference)
	if err != nil || ref.Registry == "" || ref.Repository == "" {
		return scan.Part{}, noReference(ReasonAccess, fmt.Sprintf("the image reference %q names no registry and repository", access.ImageReference), err)
	}
	digest, err := manifestDigest(ref, res)
	if err != nil {
		return scan.Part{}, err
	}
	if err := sameArtifact(digest, artifact); err != nil {
		return scan.Part{}, err
	}
	httpConfig, client, err := c.registryHTTP()
	if err != nil {
		return scan.Part{}, err
	}
	registry := ref.Registry
	if registry == "docker.io" || registry == "index.docker.io" {
		// The name of Docker Hub is not the host of its registry.
		registry = "registry-1.docker.io"
	}
	plainHTTP, err := ocmhttp.PlainHTTPFor(ctx, httpConfig, ref.Host(), ref.Scheme, false)
	if err != nil {
		return scan.Part{}, noReference(ReasonRegistry, "the registry is named with http:// and is not configured to be read in the clear", nil)
	}
	reference := &scan.Reference{OCI: registry + "/" + ref.Repository + "@" + digest}
	if err := reference.Validate(); err != nil {
		return scan.Part{}, noReference(ReasonAccess, "the image cannot be named by a reference", err)
	}

	resolved, err := download.ResolveCredentials(ctx, c.plugins, res, c.credentials)
	if err != nil {
		return scan.Part{}, err
	}
	if resolved == nil {
		// The service reads the registry as anybody does, and so does the scanner.
		return scan.Part{Reference: reference}, nil
	}
	login, err := ocicredentialsv1.ConvertToOCICredentials(resolved)
	if err != nil {
		return scan.Part{}, noReference(ReasonStaticLogin, "the credentials of the service for the registry are of a type that cannot be exchanged for a token", nil)
	}
	if login.Username == "" || login.Password == "" {
		// A token somebody configured is a static credential like any other, and a
		// refresh token stands for a login of a person.
		return scan.Part{}, noReference(ReasonStaticLogin, "the service reads the registry with a configured token, which is not exchanged", nil)
	}

	probe := registryProbe{client: client, registry: registry, repository: ref.Repository, digest: digest, plainHTTP: plainHTTP}
	status, challenge, err := probe.head(ctx, "")
	switch {
	case err != nil:
		return scan.Part{}, noReference(ReasonRegistry, "the registry could not be asked", err)
	case status == http.StatusOK:
		// The repository is public: the login of the service is not needed for it.
		return scan.Part{Reference: reference}, nil
	case status != http.StatusUnauthorized:
		return scan.Part{}, noReference(ReasonRegistry, fmt.Sprintf("the registry answered %d to a request for the manifest", status), nil)
	case !challenge.Bearer:
		return scan.Part{}, noReference(ReasonStaticLogin, "the registry has no token service: it wants the login itself with every request", nil)
	}
	token, err := fetch.RequestToken(ctx, client, fetch.TokenRequest{
		Challenge: challenge, Scope: fetch.PullScope(ref.Repository),
		Username: login.Username, Secret: login.Password, PlainHTTP: plainHTTP,
	})
	if err != nil {
		return scan.Part{}, noReference(ReasonRegistry, "the token service of the registry issued no token", err)
	}
	expires, err := checkPullToken(token, ref.Repository, time.Now())
	if err != nil {
		return scan.Part{}, noReference(ReasonToken, "the token of the registry is not handed to a scanner", err)
	}
	if status, _, err := probe.head(ctx, token.Value); err != nil || status != http.StatusOK {
		if err != nil {
			return scan.Part{}, noReference(ReasonRegistry, "the registry could not be asked", err)
		}
		return scan.Part{}, noReference(ReasonToken, fmt.Sprintf("the registry answered %d to a request for the manifest with its token", status), nil)
	}
	reference.Credential = &scan.Credential{BearerToken: token.Value, ExpiresAt: expires}
	return scan.Part{Reference: reference}, nil
}

// manifestDigest returns the digest of the manifest of an image: the one its reference
// names, or the one the component version records for the resource.
func manifestDigest(ref looseref.LooseReference, res *descriptor.Resource) (string, error) {
	recorded := ""
	if res.Digest != nil && res.Digest.NormalisationAlgorithm == descriptor.OCIArtifactDigestV1 {
		recorded = scan.DigestString(res.Digest)
	}
	named := ref.Digest
	switch {
	case named != "" && recorded != "" && named != recorded:
		return "", noReference(ReasonDigest, fmt.Sprintf("the image reference names the digest %s, the component version records %s", named, recorded), nil)
	case named != "":
		return named, nil
	case recorded != "":
		return recorded, nil
	default:
		return "", noReference(ReasonDigest, "the image is named by a tag and the component version records no digest of its manifest", nil)
	}
}

// sameArtifact reports whether the digest a scanner would fetch content by is the
// digest of the artifact the scan is about. Only then is what the scanner verified the
// artifact its findings are stored for.
func sameArtifact(fetched, artifact string) error {
	if fetched == artifact {
		return nil
	}
	return noReference(ReasonDigest, fmt.Sprintf("the content would be fetched by the digest %s, the artifact of the scan is %s: "+
		"an artifact whose component version records no digest of what a scanner fetches is identified by the hash of its downloaded content", fetched, artifact), nil)
}

// registryProbe asks a registry for the manifest of an image without reading it.
type registryProbe struct {
	client     *http.Client
	registry   string
	repository string
	digest     string
	plainHTTP  bool
}

// probeAccept is what a registry is asked to answer a manifest request with.
const probeAccept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// head asks for the manifest, with a bearer token when one is given, and returns the
// status and the challenge of the answer.
func (p registryProbe) head(ctx context.Context, token string) (int, fetch.Challenge, error) {
	scheme := "https"
	if p.plainHTTP {
		scheme = "http"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, scheme+"://"+p.registry+"/v2/"+p.repository+"/manifests/"+p.digest, nil)
	if err != nil {
		return 0, fetch.Challenge{}, err
	}
	request.Header.Set("Accept", probeAccept)
	request.Header.Set("User-Agent", referenceUserAgent)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	answer, err := p.client.Do(request)
	if err != nil {
		return 0, fetch.Challenge{}, err
	}
	defer answer.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(answer.Body, 64<<10))
	return answer.StatusCode, fetch.ParseChallenge(answer.Header), nil
}

// pullClaims is what a token of the token specification of the distribution project
// says about itself.
type pullClaims struct {
	Expires int64        `json:"exp"`
	Access  []pullAccess `json:"access"`
}

// pullAccess is one entry of the access a token grants.
type pullAccess struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// checkPullToken reports whether a token is one a scanner may hold: a JSON Web Token
// whose claims allow pulling the repository and nothing else, and that expires within
// MaxReferenceTokenLifetime. It returns when the token expires: the earlier of what
// the token says and what the token service said. The signature of the token is the
// registry's to check; what matters here is what the registry will read from it.
//
// Its errors say what is wrong with the token and never quote it.
func checkPullToken(token fetch.Token, repository string, now time.Time) (time.Time, error) {
	parts := strings.Split(token.Value, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("it is no JSON Web Token: what it allows cannot be read from it")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, errors.New("it is no JSON Web Token: what it allows cannot be read from it")
	}
	var claims pullClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, errors.New("its claims cannot be read")
	}
	if len(claims.Access) == 0 {
		return time.Time{}, errors.New("it does not say what it gives access to")
	}
	for _, access := range claims.Access {
		if access.Type != "repository" || access.Name != repository {
			return time.Time{}, fmt.Errorf("it gives access to %s %q as well", access.Type, access.Name)
		}
		if extra := slices.DeleteFunc(slices.Clone(access.Actions), func(action string) bool { return action == "pull" }); len(extra) > 0 {
			return time.Time{}, fmt.Errorf("it allows more than pulling: %s", strings.Join(extra, ", "))
		}
	}
	if !slices.ContainsFunc(claims.Access, func(access pullAccess) bool { return slices.Contains(access.Actions, "pull") }) {
		return time.Time{}, errors.New("it does not allow pulling the repository")
	}
	if claims.Expires <= 0 {
		return time.Time{}, errors.New("it does not say when it expires")
	}
	expires := time.Unix(claims.Expires, 0)
	if !token.ExpiresAt.IsZero() && token.ExpiresAt.Before(expires) {
		expires = token.ExpiresAt
	}
	switch lifetime := expires.Sub(now); {
	case lifetime <= 0:
		return time.Time{}, errors.New("it has expired already")
	case lifetime > MaxReferenceTokenLifetime:
		return time.Time{}, fmt.Errorf("it is valid for %s, longer than the %s a scanner may hold a token for", lifetime.Round(time.Second), MaxReferenceTokenLifetime)
	}
	return expires, nil
}
