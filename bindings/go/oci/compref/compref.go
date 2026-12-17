// Package compref provides functionality to parse component references used in OCM (Open Component Model).
package compref

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

var Base = slog.With(slog.String("realm", "compref"))

// ErrMissingComponent is returned by Parse when the input has a component
// separator ("//" or "/component-descriptors/") but no component name after it.
var ErrMissingComponent = errors.New("missing component after prefix")

// ErrEmptyVersion is returned by Parse when the input has a version separator
// (":") but no version after it.
var ErrEmptyVersion = errors.New("empty version after separator")

// ErrInvalidVersion is returned by Ref.ValidateVersion when the version matches
// none of the schemes of the versioning registry.
var ErrInvalidVersion = errors.New("invalid version")

const (
	// ComponentRegex is the regular expression used to validate component names.
	// It is a DNS-style name with an alphabetic top-level label, followed by one or
	// more OCI repository path segments; path segments may start with or consist only of
	// digits. This is syntactic alignment with the OCI repository path grammar, subject to
	// OCM-specific restrictions such as the alphabetic top-level label. A match does not by
	// itself guarantee storage: the full repository path length
	// (<subPath>/component-descriptors/<name>) is enforced by the storage backend.
	// For details see https://github.com/open-component-model/ocm-spec/blob/main/doc/01-model/02-elements-toplevel.md#component-identity
	ComponentRegex = `^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*[.][a-z]{2,}(/[a-z0-9]+(([.]|_|__|-+)[a-z0-9]+)*)+$`
	// VersionRegex is the regular expression used to validate semantic versioning in "loose" format.
	// It allows for optional "v" prefix, and supports pre-release and build metadata.
	// The regex is based on the semantic versioning specification (https://semver.org/spec/v2.0.0.html).
	VersionRegex = `^[v]?(0|[1-9]\d*)(?:\.(0|[1-9]\d*))?(?:\.(0|[1-9]\d*))?(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`
	// DigestRegex is the regular expression used to validate digests as part of a component reference.
	DigestRegex = `[A-Za-z][A-Za-z0-9]*(?:[-_+.][A-Za-z][A-Za-z0-9]*)*[:][[:xdigit:]]{32,}`
)

var (
	componentRegex = regexp.MustCompile(ComponentRegex)
	digestRegex    = regexp.MustCompile(DigestRegex)
	// reservedComponentSegmentRegex matches the "component-descriptors" path segment,
	// which is reserved for the storage mapping and must not appear in a component name.
	reservedComponentSegmentRegex = regexp.MustCompile(`(^|/)component-descriptors(/|$)`)
)

// DefaultPrefix is the default prefix used for component descriptors.
const DefaultPrefix = "component-descriptors"

// MaxComponentNameLength is the maximum length of a component name, matching the
// maxLength of $defs.componentName in the descriptor v2 and constructor v1 schemas.
const MaxComponentNameLength = 255

// ctfArchiveExtensions is the list of archive file extensions that should be treated as CTF
var ctfArchiveExtensions = [...]string{".tar.gz", ".tgz", ".tar"}

// ValidPrefixes is the list of valid prefixes for structured component references
var ValidPrefixes = []string{
	DefaultPrefix, // for component descriptors this is the default prefix
	"",            // empty prefix is also valid, indicating no specific prefix
}

var RepositoryScheme = runtime.NewScheme(runtime.WithAllowUnknown())

func init() {
	repository.MustAddToScheme(RepositoryScheme)
	repository.MustAddLegacyToScheme(RepositoryScheme)
}

// Ref represents the parsed structure of an OCM component reference.
// A component reference is a string that uniquely identifies a component in a repository.
//
// The format of a component reference is:
//
//	[<type>::]<repository>/[<valid-prefix>]/<component>[:<version>][@<digest>]
//
// For valid prefixes, see ValidPrefixes.
// For valid components, see ComponentRegex.
// Versions are not checked against a versioning scheme, see Ref.ValidateVersion.
// For valid digests, see DigestRegex.
type Ref struct {
	// Type represents the repository type (e.g., "oci", "ctf")
	Type string

	// Repository is the location of the component repository
	Repository runtime.Typed

	// Prefix is an optional path element that helps structure components within a repository
	// It can only be one of ValidPrefixes.
	Prefix string

	// Component is the name of the component.
	// Validated as per ComponentRegex.
	Component string

	// Version is the version of the component. It can be specified without Digest,
	// in which case it is a "soft" version pinning in that the content behind the version
	// can change without the specification becoming invalid.
	// Parse does not check it against a versioning scheme, see ValidateVersion.
	Version string

	// Digest is an optional pin of the component version, "[<normalisation>+]<hash>:<hex>".
	// Without a normalisation (e.g. sha256:abcd...) it is the OCI digest of the image index or
	// manifest the component version is stored as (what its version tag resolves to); the
	// component version is read from that artifact, so the Version may be omitted.
	// With one (e.g. jsonNormalisation.v4alpha1+sha256:abcd...) it is the hash of the descriptor
	// normalised with that algorithm ("/" written as "."), the value OCM signatures sign, and the
	// Version must be set. If present, the resolved component version MUST have this digest; it is
	// more authoritative than the Version.
	// Validates as per DigestRegex; see repository.ParseDigestPin for its interpretation.
	Digest string
}

func (ref *Ref) String() string {
	var sb strings.Builder
	if ref.Type != "" {
		sb.WriteString(ref.Type + "::")
	}

	switch repo := ref.Repository.(type) {
	case *ociv1.Repository:
		sb.WriteString(repo.BaseUrl)
		if repo.SubPath != "" {
			sb.WriteRune('/')
			sb.WriteString(repo.SubPath)
		}
	case *ctfv1.Repository:
		sb.WriteString(repo.FilePath)
	}

	sb.WriteRune('/')
	sb.WriteString(ref.Prefix)
	sb.WriteRune('/')
	sb.WriteString(ref.Component)

	if ref.Version != "" {
		sb.WriteString(":" + ref.Version)
	}
	if ref.Digest != "" {
		sb.WriteString("@" + ref.Digest)
	}
	return sb.String()
}

func (ref *Ref) Identity() runtime.Identity {
	id := runtime.Identity{}
	if ref.Component != "" {
		id[descruntime.IdentityAttributeName] = ref.Component
	}
	if ref.Version != "" {
		id[descruntime.IdentityAttributeVersion] = ref.Version
	}
	return id
}

// Parse parses an input string into a Ref.
// Accepted inputs are of the forms
//
//   - [ctf::][<file path>/[<DefaultPrefix>]/<component id>[:<version>][@<digest>]
//   - [oci::][<registry>/<repository>/[<DefaultPrefix>]/<component id>[:<version>][@<digest>]
//   - localhost[:<port>]/[<DefaultPrefix>]/<component id>[:<version>] - localhost special cases
//
// Not accepted cases that were valid in old OCM:
//
//   - [type::][<repositorySpecJSON>/[<DefaultPrefix>]/<component id>[:<version>] - arbitrary repository definitions
//
// All non-supported special cases are currently under review of being accepted forms.
//
// Parse checks syntax only. Which versions are valid depends on the versioning
// configuration, so the version is checked separately with Ref.ValidateVersion.
//
// This code roughly resembles
// https://github.com/open-component-model/ocm/blob/2ea69c7ecca1e8be7e9d9f94dfdcac6090f1c69d/api/oci/ref_test.go
// in a much smaller scope and size and will grow over time.
func Parse(input string, opts ...Option) (*Ref, error) {
	ref := &Ref{}
	originalInput := input

	parsedOptions := Options{}
	for _, o := range opts {
		if err := o.Apply(&parsedOptions); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	// Step 1: Extract optional type
	if idx := strings.Index(input, "::"); idx != -1 {
		ref.Type = input[:idx]
		input = input[idx+2:]
	}

	if isWindowsAbsPath(input) {
		// normalize Windows backslash path separators
		input = strings.ReplaceAll(input, `\`, `/`)
	}

	// Step 2: Extract optional digest (e.g., @sha256:...)
	var digestPart string
	if idx := strings.LastIndex(input, "@"); idx != -1 && !strings.Contains(input[idx:], "/") {
		digestPart = input[idx+1:]
		input = input[:idx]

		if !digestRegex.MatchString(digestPart) {
			return nil, fmt.Errorf("invalid digest %q in %q, must match %q", digestPart, originalInput, DigestRegex)
		}

		ref.Digest = digestPart
	}

	// Step 3: Extract optional version (e.g., :1.2.3)
	var hasVersionSeparator bool
	if idx := strings.LastIndex(input, ":"); idx != -1 && !strings.Contains(input[idx:], "/") {
		hasVersionSeparator = true
		ref.Version = input[idx+1:]
		input = input[:idx]
	}

	// Step 4: Find prefix
	foundPrefix := false
	for _, prefix := range ValidPrefixes {
		token := "/" + prefix + "/"
		if idx := strings.LastIndex(input, token); idx != -1 {
			repoSpec := input[:idx]
			rest := input[idx+len(token):]

			if rest == "" {
				return nil, fmt.Errorf("%w in %q", ErrMissingComponent, originalInput)
			}

			ref.Prefix = prefix
			ref.Component = rest
			input = repoSpec
			foundPrefix = true
			break
		}
	}

	if !foundPrefix {
		return nil, fmt.Errorf("no valid descriptor prefix found in %q (expected one of: %v)", originalInput, ValidPrefixes)
	}

	// Step 5: Validate component name
	if !componentRegex.MatchString(ref.Component) {
		return nil, fmt.Errorf("invalid component name %q in %q, must match %q", ref.Component, originalInput, ComponentRegex)
	}
	if len(ref.Component) > MaxComponentNameLength {
		return nil, fmt.Errorf("invalid component name %q in %q, must not exceed %d characters", ref.Component, originalInput, MaxComponentNameLength)
	}
	if reservedComponentSegmentRegex.MatchString(ref.Component) {
		return nil, fmt.Errorf("invalid component name %q in %q, the %q segment is reserved for the storage mapping", ref.Component, originalInput, DefaultPrefix)
	}

	// Checked only once the input is a valid component reference: a repository
	// path may itself end in ":", also behind "//" (for example
	// "$TMPDIR/archive:" on macOS, where $TMPDIR ends in "/").
	if hasVersionSeparator && ref.Version == "" {
		return nil, fmt.Errorf("%w in %q", ErrEmptyVersion, originalInput)
	}

	// Step 6: Build repository object using ParseRepository
	var repositoryRef string
	if ref.Type != "" {
		repositoryRef = ref.Type + "::" + input
	} else {
		repositoryRef = input
	}

	repository, err := ParseRepository(repositoryRef, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to parse repository: %w", err)
	}

	ref.Repository = repository

	// Extract the type from the parsed repository for consistency
	if ref.Type == "" {
		switch repository.(type) {
		case *ociv1.Repository:
			ref.Type = runtime.NewVersionedType(ociv1.Type, ociv1.Version).String()
		case *ctfv1.Repository:
			ref.Type = runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String()
		}
	}

	return ref, nil
}

// ValidateVersion reports whether the version of ref is valid under registry
// (nil: versioning.Default(), loose semver). It returns an error wrapping
// ErrInvalidVersion that names the version and the registry's schemes, or nil
// when ref has no version.
func (ref *Ref) ValidateVersion(registry *versioning.Registry) error {
	if ref.Version == "" {
		return nil
	}
	if registry == nil {
		registry = versioning.Default()
	}
	if registry.Valid(ref.Version) {
		return nil
	}
	return fmt.Errorf("%w %q of component %q: matches none of the configured versioning schemes %v",
		ErrInvalidVersion, ref.Version, ref.Component, schemeNames(registry))
}

func schemeNames(registry *versioning.Registry) []string {
	schemes := registry.Schemes()
	names := make([]string, 0, len(schemes))
	for _, s := range schemes {
		names = append(names, s.Name())
	}
	return names
}

// ParseRepository parses a repository reference string and returns a typed repository object.
// It accepts repository strings in the format:
//   - [<type>::]<repository-ref>
//
// Where type can be "ctf" or "oci", and repository reference is the actual repository location.
// If no type is specified, it will be guessed using heuristics.
func ParseRepository(repoRef string, opts ...Option) (runtime.Typed, error) {
	options, err := NewOptions(opts...)
	if err != nil {
		return nil, err
	}

	originalInput := repoRef
	input := repoRef

	// Extract optional type
	var repoType string
	if idx := strings.Index(input, "::"); idx != -1 {
		repoType = input[:idx]
		input = input[idx+2:]
	}

	// Resolve type if isn't explicitly given
	if repoType == "" {
		t, err := guessType(input)
		if err != nil {
			return nil, fmt.Errorf("failed to detect repository type from %q: %w", input, err)
		}
		Base.Debug("ocm had to guess your repository type", "type", t, "input", input)
		repoType = t
	}

	// Build repository object
	rtyp, err := runtime.TypeFromString(repoType)
	if err != nil {
		return nil, fmt.Errorf("unknown type %q in %q: %w", repoType, originalInput, err)
	}

	typed, err := RepositoryScheme.NewObject(rtyp)
	if err != nil {
		return nil, fmt.Errorf("failed to create repository of type %q: %w", repoType, err)
	}

	switch t := typed.(type) {
	case *ociv1.Repository:
		// For OCI repositories, we accept URLs with or without a scheme.
		// If a scheme is provided (e.g., https, http, oci), keep it in the resulting string.
		// If no scheme is provided, return a string without scheme containing host, optional port, and path.
		// The path component is extracted as SubPath.
		uri, err := runtime.ParseURLAndAllowNoScheme(input)
		if err != nil {
			return nil, fmt.Errorf("failed to parse repository URI %q: %w", input, err)
		}
		if uri.Scheme != "" {
			// Include scheme in BaseUrl: "https://registry.io:443"
			t.BaseUrl = fmt.Sprintf("%s://%s", uri.Scheme, uri.Host)
		} else {
			// No scheme, just hostname and optional port: "registry.io:443"
			t.BaseUrl = uri.Host
		}

		// Extract SubPath from the path component if present. Trim slashes so a
		// trailing slash (ghcr.io/org/) does not leak into SubPath and produce
		// "org//component-descriptors/...".
		if sub := strings.Trim(uri.Path, "/"); sub != "" {
			t.SubPath = sub
		}
	case *ctfv1.Repository:
		t.FilePath = input
		if options.CTFAccessMode != "" {
			Base.Debug("overriding ctf access mode for repository reference", "mode", options.CTFAccessMode, "ref", repoRef)
			t.AccessMode = options.CTFAccessMode
		}
	default:
		return nil, fmt.Errorf("unsupported repository type: %q", repoType)
	}

	return typed, nil
}

// guessType tries to guess the repository type ("ctf" or "oci")
// from an untyped repository specification string.
//
// You may ask yourself why this is needed.
// The reason is that there are some repository strings that are indistinguishable from being either
// a CTF or OCI repository. For example,
// "github.com/organization/repository" could be an OCI repository without a Scheme,
// but it could also be a file path to a CTF in the subfolders "github.com", "organization" and "repository".
//
// It uses a practical set of heuristics:
//   - If it has a URL scheme ("file://"), assume CTF
//   - If it's an absolute filesystem path, assume CTF
//   - If it's a relative filesystem path, assume CTF
//   - If it contains a colon (e.g., "localhost:5000"), assume OCI
//   - If it looks like an archive file (tar.gz, tgz or tar), assume CTF
//   - If it looks like a domain (contains dots like ".com", ".io", etc.), assume OCI
//   - Otherwise fallback to CTF
func guessType(repository string) (string, error) {
	// Windows absolute paths (e.g., C:\path or D:/path) must be detected before URL parsing
	if isWindowsAbsPath(repository) {
		return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
	}

	// Try parsing as URL first
	if u, err := url.Parse(repository); err == nil {
		if u.Scheme == "file" {
			return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
		}
		if u.Scheme != "" {
			// Any other scheme (e.g., https) implies OCI
			return runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(), nil
		}
	}

	cleaned := filepath.Clean(repository)

	// Absolute filesystem path → assume CTF. On Windows, IsAbs is false for a
	// rooted path without a drive letter ("/tmp/archive", `\tmp\archive`).
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, string(filepath.Separator)) {
		return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
	}

	// Relative filesystem path -> assume CTF
	if split := strings.Split(cleaned, string(filepath.Separator)); len(split) > 1 {
		// only the leading `..` remain after filepath.Clean, all others
		// are folded away, so only the first element needs to be
		// checked.
		if split[0] == ".." {
			return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
		}
	}
	// Also check "./"; "/" is a valid separator on Windows too.
	if strings.HasPrefix(repository, "./") || strings.HasPrefix(repository, "."+string(filepath.Separator)) {
		return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
	}

	// Contains colon (e.g., localhost:5000), or is localhost without port → assume OCI
	if strings.Contains(cleaned, ":") || cleaned == "localhost" {
		return runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(), nil
	}

	// Check if it looks like an archive file → assume CTF
	if looksLikeArchive(cleaned) {
		return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
	}

	// Contains domain-looking part (e.g., github.com, ghcr.io) → assume OCI
	if looksLikeDomain(cleaned) {
		return runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(), nil
	}

	// Default fallback: assume CTF
	return runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(), nil
}

// looksLikeArchive checks if the string ends with tar.gz or tgz archive file extensions.
// This helps identify repository strings that point to archive files, which should be treated as CTF.
func looksLikeArchive(s string) bool {
	s = strings.ToLower(s)
	for _, ext := range ctfArchiveExtensions {
		if strings.HasSuffix(s, ext) {
			return true
		}
	}
	return false
}

// isWindowsAbsPath checks if the string looks like a Windows absolute path (e.g., C:\foo or D:/bar).
// This is needed because url.Parse interprets the single-letter drive prefix as a URL scheme.
// This will only be relevant when running on Windows, but it doesn't hurt to have this check in place for cross-platform compatibility.
// TODO(matthiasbruns) Move os dependant code into _windows.go files https://github.com/open-component-model/ocm-project/issues/902
func isWindowsAbsPath(s string) bool {
	return len(s) >= 3 && unicode.IsLetter(rune(s[0])) && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}

// looksLikeDomain checks if the string contains a dot with non-numeric parts (heuristic).
// this makes it so that a path like "my.path" is always considered a domain, and if it should
// be interpreted as path, it needs to be passed explicitly
func looksLikeDomain(s string) bool {
	if strings.Contains(s, ".") {
		for _, part := range strings.Split(s, ".") {
			if part == "" {
				continue
			}
			for _, r := range part {
				if unicode.IsLetter(r) {
					return true
				}
			}
		}
	}
	return false
}
