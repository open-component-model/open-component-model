package scan

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
)

// redacted stands for a secret wherever a value that holds one is printed.
const redacted = "[redacted]"

// Reference says where a scanner fetches content from that it is not handed: the part
// of a target of kind TargetKindReference. Exactly one of OCI and URL is set. Content
// is always named by its digest, and a scanner scans nothing that does not have it.
type Reference struct {
	// OCI is an OCI reference by digest, "<registry>/<repository>@<algorithm>:<hex>":
	// an image manifest or an image index. It has no scheme and no tag. A scanner
	// fetches every platform the manifest names, as an OCI layout part holds them.
	OCI string
	// URL is an https URL that returns the content as it is.
	URL string
	// Digest is the digest of what URL returns, as "<algorithm>:<hex>". It is required
	// with URL and empty with OCI, whose reference carries the digest.
	Digest string
	// Credential is what the scanner authenticates with where the content is. Nil
	// means that the content is read anonymously.
	Credential *Credential
}

// Credential is what a scanner is given to fetch the content of one reference: a
// bearer token that is short-lived and limited to reading that content. A scanner
// uses it for the scan it came with and keeps it nowhere.
//
// A credential never prints its token: formatted, logged, marshalled as JSON or as
// part of an error it shows a placeholder or nothing.
type Credential struct {
	// BearerToken is sent as "Authorization: Bearer <token>" to the host of the
	// reference, and to no other host.
	BearerToken string `json:"-"`
	// ExpiresAt is when the token stops being accepted. Zero when the issuer of the
	// token did not say.
	ExpiresAt time.Time
}

// Expired reports whether the credential has an expiry that has passed at now.
func (c Credential) Expired(now time.Time) bool {
	return !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)
}

// String returns the credential without its token.
func (c Credential) String() string {
	if c.ExpiresAt.IsZero() {
		return "bearer token " + redacted
	}
	return "bearer token " + redacted + " until " + c.ExpiresAt.UTC().Format(time.RFC3339)
}

// GoString returns the credential without its token.
func (c Credential) GoString() string { return "scan.Credential{" + c.String() + "}" }

// Format prints the credential without its token, whatever the verb.
func (c Credential) Format(state fmt.State, _ rune) { _, _ = state.Write([]byte(c.String())) }

// LogValue returns the credential without its token.
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.String()) }

// String returns where the reference points to. It names no credential.
func (r Reference) String() string {
	if r.OCI != "" {
		return r.OCI
	}
	return r.URL + "@" + r.Digest
}

// GoString returns where the reference points to. It names no credential.
func (r Reference) GoString() string { return "scan.Reference{" + r.String() + "}" }

// LogValue returns where the reference points to. It names no credential.
func (r Reference) LogValue() slog.Value { return slog.StringValue(r.String()) }

// Validate checks that the reference names exactly one place, by digest: an OCI
// reference that ends in "@<algorithm>:<hex>" and has neither scheme nor tag, or an
// https URL without user information together with a digest. A credential needs a
// token.
func (r Reference) Validate() error {
	switch {
	case r.OCI == "" && r.URL == "":
		return errors.New("a reference names an OCI reference or a URL")
	case r.OCI != "" && r.URL != "":
		return errors.New("a reference names either an OCI reference or a URL, not both")
	case r.Credential != nil && r.Credential.BearerToken == "":
		return errors.New("the credential of a reference has no bearer token")
	}
	if r.OCI != "" {
		if r.Digest != "" {
			return errors.New("an OCI reference carries its digest itself")
		}
		_, _, _, err := SplitOCIReference(r.OCI)
		return err
	}
	parsed, err := url.Parse(r.URL)
	switch {
	case err != nil:
		return fmt.Errorf("invalid URL of a reference: %w", err)
	case parsed.Scheme != "https" || parsed.Host == "":
		return fmt.Errorf("the URL of a reference must be an https URL with a host, got %q", parsed.Redacted())
	case parsed.User != nil:
		return errors.New("the URL of a reference must not carry user information")
	}
	if _, _, err := splitDigest(r.Digest); err != nil {
		return fmt.Errorf("a reference by URL needs the digest of its content: %w", err)
	}
	return nil
}

// SplitOCIReference splits an OCI reference by digest,
// "<registry>/<repository>@<algorithm>:<hex>", into its registry (host and optional
// port), its repository and its digest. It fails for a reference with a scheme, with a
// tag, without registry or repository, and for a digest that is not a hexadecimal
// SHA-256 or SHA-512.
func SplitOCIReference(reference string) (registry, repository, digest string, err error) {
	name, digest, found := strings.Cut(reference, "@")
	if !found {
		return "", "", "", fmt.Errorf("OCI reference %q names no digest", reference)
	}
	if _, _, err := splitDigest(digest); err != nil {
		return "", "", "", fmt.Errorf("OCI reference %q: %w", reference, err)
	}
	registry, repository, found = strings.Cut(name, "/")
	switch {
	case strings.Contains(name, "://"):
		return "", "", "", fmt.Errorf("OCI reference %q must not have a scheme", reference)
	case !found || registry == "" || repository == "":
		return "", "", "", fmt.Errorf("OCI reference %q must name a registry and a repository", reference)
	case strings.ContainsAny(name, " \t\r\n?#@") || strings.Contains(repository, ":"):
		return "", "", "", fmt.Errorf("OCI reference %q must name a repository without tag", reference)
	}
	return registry, repository, digest, nil
}

// splitDigest splits "<algorithm>:<hex>" for the algorithms content is named by.
func splitDigest(digest string) (algorithm, hex string, err error) {
	algorithm, hex, _ = strings.Cut(digest, ":")
	var length int
	switch algorithm {
	case "sha256":
		length = 64
	case "sha512":
		length = 128
	default:
		return "", "", fmt.Errorf("digest %q is not of the form sha256:<hex> or sha512:<hex>", digest)
	}
	if len(hex) != length || strings.Trim(hex, "0123456789abcdef") != "" {
		return "", "", fmt.Errorf("digest %q is not %d lower case hexadecimal digits", digest, length)
	}
	return algorithm, hex, nil
}

// FetchesByReference reports whether the scanner declares that it fetches content
// itself: it lists TargetKindReference.
func (c Capabilities) FetchesByReference() bool {
	return c.AcceptsTarget(TargetKindReference)
}
