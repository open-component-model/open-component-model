package compref

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func Test_ComponentReference(t *testing.T) {
	cases := []struct {
		input                  string
		expected               *Ref
		ignoreSemverValidation bool
		err                    assert.ErrorAssertionFunc
	}{
		{
			input: "github.com/open-component-model/ocm//ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "github.com/open-component-model/ocm/component-descriptors/ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "oci::github.com/open-component-model/ocm/component-descriptors/ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "oci::http://github.com/open-component-model/ocm/component-descriptors/ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "http://github.com",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "oci::github.com:8080/open-component-model/ocm/component-descriptors/ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "github.com:8080",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "./my-path//ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					FilePath: "./my-path",
				},
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "ctf::./my-path//ocm.software/ocmcli:0.23.0",
			expected: &Ref{
				Type: "ctf",
				Repository: &ctfv1.Repository{
					FilePath: "./my-path",
				},
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
			},
			err: assert.NoError,
		},
		{
			input: "ctf::./my-path//ocm.software/ocmcli",
			expected: &Ref{
				Type: "ctf",
				Repository: &ctfv1.Repository{
					FilePath: "./my-path",
				},
				Component: "ocm.software/ocmcli",
			},
			err: assert.NoError,
		},

		{
			input: "oci::https://ghcr.io/open-component-model/ocm/component-descriptors/ocm.software/cli:1.0.0",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "https://ghcr.io",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "1.0.0",
			},
			err: assert.NoError,
		},
		{
			input: "ctf::/tmp/ctfrepo/component-descriptors/ocm.software/cli:0.1.0",
			expected: &Ref{
				Type: "ctf",
				Repository: &ctfv1.Repository{
					FilePath: "/tmp/ctfrepo",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "0.1.0",
			},
			err: assert.NoError,
		},
		{
			input: "./relative/path/component-descriptors/ocm.software/component:2.0.0",
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					FilePath: "./relative/path",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/component",
				Version:   "2.0.0",
			},
			err: assert.NoError,
		},
		{
			input: "github.com/mandelsoft/ocm/component-descriptors/ocm.software/component",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "mandelsoft/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/component",
			},
			err: assert.NoError,
		},
		{
			input: "oci::ghcr.io/project/component-descriptors/ocm.software/cmp:0.5.1",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "ghcr.io",
					SubPath: "project",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cmp",
				Version:   "0.5.1",
			},
			err: assert.NoError,
		},
		{
			input: "/absolute/path/component-descriptors/ocm.software/cmp:0.5.1",
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					FilePath: "/absolute/path",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cmp",
				Version:   "0.5.1",
			},
			err: assert.NoError,
		},
		{
			input: "oci::localhost:5000/open-component-model/ocm/component-descriptors/ocm.software/test:1.2.3",
			expected: &Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "localhost:5000",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/test",
				Version:   "1.2.3",
			},
			err: assert.NoError,
		},
		{
			input: "localhost:5000/open-component-model/ocm/component-descriptors/ocm.software/test:1.2.3",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "localhost:5000",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/test",
				Version:   "1.2.3",
			},
			err: assert.NoError,
		},
		{
			input: "github.com/open-component-model/ocm//ocm.software/ocmcli:0.23.0@sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Component: "ocm.software/ocmcli",
				Version:   "0.23.0",
				Digest:    "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			},
			err: assert.NoError,
		},
		{
			input: "github.com/open-component-model/ocm//ocm.software/ocmcli@sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Component: "ocm.software/ocmcli",
				Digest:    "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			},
			err: assert.NoError,
		},
		{
			// Regression test for https://github.com/open-component-model/open-component-model/issues/1776
			input: `C:\TEMP\ctf\component-descriptors\ocm.software/cli:0.1.0`,
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					// Backslashes are normalized to forward slashes during parsing.
					FilePath: "C:/TEMP/ctf",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "0.1.0",
			},
			err: assert.NoError,
		},
		{
			input: `D:/TEMP/ctf/component-descriptors/ocm.software/cli:0.1.0`,
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					FilePath: "D:/TEMP/ctf",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "0.1.0",
			},
			err: assert.NoError,
		},
		{
			input: `C:\TEMP\ctf//ocm.software/cli:0.1.0`,
			expected: &Ref{
				Type: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String(),
				Repository: &ctfv1.Repository{
					FilePath: "C:/TEMP/ctf",
				},
				Component: "ocm.software/cli",
				Version:   "0.1.0",
			},
			err: assert.NoError,
		},
		{
			input:    "github.com/open-component-model/ocm//ocm.software/ocmcli:invalid-0.23.0",
			expected: nil,
			err: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.Error(t, err, i...) && strings.Contains(err.Error(), "invalid version format")
			},
		},
		{
			input: "github.com/open-component-model/ocm//ocm.software/ocmcli:invalid-0.23.0",
			expected: &Ref{
				Type: runtime.NewVersionedType(ociv1.Type, ociv1.Version).String(),
				Repository: &ociv1.Repository{
					BaseUrl: "github.com",
					SubPath: "open-component-model/ocm",
				},
				Component: "ocm.software/ocmcli",
				Version:   "invalid-0.23.0",
			},
			ignoreSemverValidation: true,
			err:                    assert.NoError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			t.Logf("%q", tc.input)
			r := require.New(t)
			var opts []Option
			if tc.ignoreSemverValidation {
				opts = append(opts, IgnoreSemverCompatibility())
			}
			parsed, err := Parse(tc.input, opts...)
			tc.err(t, err)
			if err != nil {
				return
			}
			r.NotNil(parsed)
			if tc.expected != nil && tc.expected.Type != "" {
				if typ, err := runtime.TypeFromString(parsed.Type); err == nil {
					tc.expected.Repository.SetType(typ)
				}
			}
			if tc.expected != nil {
				r.Equal(tc.expected, parsed)
			}
		})
	}
}

func Test_ComponentReference_Permutations(t *testing.T) {
	typePart := []struct {
		prefix string
	}{
		{""},
		{"oci::"},
		{runtime.NewVersionedType(ociv1.Type, ociv1.Version).String() + "::"},
		{"ctf::"},
		{runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String() + "::"},
	}

	repoPart := []struct {
		input string
		oci   bool
	}{
		{"https://github.com/open-component-model/ocm", true},
		{"http://github.com/open-component-model/ocm", true},
		{"oci://github.com/open-component-model/ocm", true},
		{"github.com/open-component-model/ocm", true},
		{"localhost:5000/open-component-model/ocm", true},
		{"./local/path", false},
		{"file://./local/path", false},
		{"/absolute/path", false},
		{"D:/data/archive", false},
		{"1.2.3.5:5000/open-component-model/ocm", true},
	}

	prefixes := []string{
		"", // No prefix
		DefaultPrefix,
	}

	components := []string{
		"ocm.software/cli",
		"ocm.software/ocmcli",
	}

	versions := []string{
		"", ":1.2.3", ":v0.1.0",
	}

	digests := []string{
		"", "@sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
	}

	i := 0
	for _, repoTypePrefix := range typePart {
		for _, repo := range repoPart {
			for _, repositoryPrefix := range prefixes {
				for _, componentName := range components {
					for _, componentVersion := range versions {
						for _, componentDigest := range digests {
							// build reference string
							repositoryInput := repoTypePrefix.prefix + repo.input
							repositoryInput += "/" + repositoryPrefix + "/"
							repositoryInput += componentName + componentVersion + componentDigest

							var typ string
							switch repoTypePrefix.prefix {
							case "":
								if repo.oci {
									typ = runtime.NewVersionedType(ociv1.Type, ociv1.Version).String()
								} else {
									typ = runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String()
								}
							default:
								typ = strings.TrimSuffix(repoTypePrefix.prefix, "::")
							}

							// build expected Ref
							var expectedRepository runtime.Typed
							switch typ {
							case "oci", runtime.NewVersionedType(ociv1.Type, ociv1.Version).String():
								// For OCI repositories, need to separate BaseUrl and SubPath
								ociRepo := &ociv1.Repository{}
								// Parse the repo.input to extract BaseUrl and SubPath
								if uri, err := runtime.ParseURLAndAllowNoScheme(repo.input); err == nil {
									if uri.Scheme != "" {
										ociRepo.BaseUrl = fmt.Sprintf("%s://%s", uri.Scheme, uri.Host)
									} else {
										ociRepo.BaseUrl = uri.Host
									}
									if uri.Path != "" && uri.Path != "/" {
										ociRepo.SubPath = strings.TrimPrefix(uri.Path, "/")
									}
								} else {
									// Fallback to original input if parsing fails
									ociRepo.BaseUrl = repo.input
								}
								expectedRepository = ociRepo
							case "ctf", runtime.NewVersionedType(ctfv1.Type, ctfv1.Version).String():
								// Windows backslash paths are normalized to forward slashes during parsing.
								expectedFilePath := repo.input
								if isWindowsAbsPath(expectedFilePath) {
									expectedFilePath = strings.ReplaceAll(expectedFilePath, `\`, `/`)
								}
								expectedRepository = &ctfv1.Repository{FilePath: expectedFilePath}
							}

							expected := &Ref{
								Type:       typ,
								Repository: expectedRepository,
								Prefix:     repositoryPrefix,
								Component:  componentName,
							}
							if expected.Type != "" {
								if typ, err := runtime.TypeFromString(expected.Type); err == nil {
									expected.Repository.SetType(typ)
								}
							}

							if strings.HasPrefix(componentVersion, ":") {
								expected.Version = componentVersion[1:]
							}
							if strings.HasPrefix(componentDigest, "@") {
								expected.Digest = componentDigest[1:]
							}

							t.Run(fmt.Sprintf("perm-%03d", i), func(t *testing.T) {
								t.Logf("%q", repositoryInput)
								parsed, err := Parse(repositoryInput)
								require.NoError(t, err)
								a := assert.New(t)
								a.Equalf(expected, parsed, "input %q was incorrectly parsed", repositoryInput)
								a.Containsf(parsed.String(), componentName, "input %q did not serialize properly", repositoryInput)
							})
							i++
						}
					}
				}
			}
		}
	}
}

func TestParseRepository(t *testing.T) {
	tests := []struct {
		name           string
		repoRef        string
		expectedType   runtime.Type
		validateResult func(t *testing.T, result runtime.Typed, repoSpec string)
	}{
		{
			name:         "OCI Registry - GitHub Container Registry",
			repoRef:      "ghcr.io/my-org/my-repo",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "my-org/my-repo", repo.SubPath)
			},
		},
		{
			// A trailing slash must not leak into SubPath; otherwise the
			// reference becomes "org//component-descriptors/...".
			name:         "OCI Registry - trailing slash",
			repoRef:      "ghcr.io/org/",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "org", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - nested with trailing slash",
			repoRef:      "ghcr.io/org/sub/",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "org/sub", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - localhost with port",
			repoRef:      "localhost:5000/my-repo",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "localhost:5000", repo.BaseUrl)
				require.Equal(t, "my-repo", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - IP with port",
			repoRef:      "1.2.3.4:5000/my-repo",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "1.2.3.4:5000", repo.BaseUrl)
				require.Equal(t, "my-repo", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - HTTPS URL",
			repoRef:      "https://registry.example.com/my-repo",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "https://registry.example.com", repo.BaseUrl)
				require.Equal(t, "my-repo", repo.SubPath)
			},
		},
		{
			name:         "CTF Archive - relative path",
			repoRef:      "./non-existing-archive",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - parent relative path",
			repoRef:      "../relative/path",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - deep parent relative path",
			repoRef:      "../../../relative/path",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - relative in the middle",
			repoRef:      "../a/../b",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - file URL with relative",
			repoRef:      "file://../rel/archive",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "OCI Registry - HTTPS URL with relative",
			repoRef:      "https://ghcr.io/a/../b",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "https://ghcr.io", repo.BaseUrl)
				require.Equal(t, "a/../b", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - explicit type, HTTP URL with relative",
			repoRef:      "oci::http://github.com/open-component-model/ocm/../ocm",
			expectedType: runtime.NewUnversionedType("oci"),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "http://github.com", repo.BaseUrl)
				require.Equal(t, "open-component-model/ocm/../ocm", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - relative resolves to domain",
			repoRef:      "ghcr.io/my-org/repo/../repo",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "my-org/repo/../repo", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - dots inside a registry path segment",
			repoRef:      "ghcr.io/team..name",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "team..name", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - dots inside a path segment behind a port",
			repoRef:      "localhost:5000/a..b",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "localhost:5000", repo.BaseUrl)
				require.Equal(t, "a..b", repo.SubPath)
			},
		},
		{
			name:         "OCI Registry - relative behind a port",
			repoRef:      "registry.io:5000/x/../y",
			expectedType: runtime.NewVersionedType(ociv1.Type, ociv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "registry.io:5000", repo.BaseUrl)
				require.Equal(t, "x/../y", repo.SubPath)
			},
		},
		{
			name:         "CTF Archive - relative path",
			repoRef:      "./test.path.with.dot",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name: "CTF Archive - relative path with addition traversal",
			// resolves to ../neighbour
			repoRef:      "test/../../neighbour",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - absolute path",
			repoRef:      "/tmp/test-archive",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			// Regression test for https://github.com/open-component-model/open-component-model/issues/1776
			name:         "CTF Archive - Windows absolute path with backslash",
			repoRef:      `C:\TEMP\ctf`,
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - Windows absolute path with forward slash",
			repoRef:      `D:/TEMP/ctf`,
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - Windows path with nested directories",
			repoRef:      `C:\Users\test\repos\my-archive`,
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "CTF Archive - file URL",
			repoRef:      "file://./local/transport-archive",
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoSpec, repo.FilePath)
			},
		},
		{
			name:         "OCI Registry with explicit type",
			repoRef:      "oci::ghcr.io/my-org/my-repo",
			expectedType: runtime.NewUnversionedType("oci"),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ociv1.Repository)
				require.True(t, ok, "expected *ociv1.Repository")
				require.Equal(t, "ghcr.io", repo.BaseUrl)
				require.Equal(t, "my-org/my-repo", repo.SubPath)
			},
		},
		{
			name:         "CTF Archive with explicit type",
			repoRef:      "ctf::./local/archive",
			expectedType: runtime.NewUnversionedType("ctf"),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, "./local/archive", repo.FilePath)
			},
		},
	}

	// Append test cases for all CTF archive extensions
	for _, ext := range []string{"tar.gz", "tgz", "tar"} {
		repoPath := "archive." + ext
		tests = append(tests, struct {
			name           string
			repoRef        string
			expectedType   runtime.Type
			validateResult func(t *testing.T, result runtime.Typed, repoSpec string)
		}{
			name:         fmt.Sprintf("CTF Archive - %s", ext),
			repoRef:      repoPath,
			expectedType: runtime.NewVersionedType(ctfv1.Type, ctfv1.Version),
			validateResult: func(t *testing.T, result runtime.Typed, repoSpec string) {
				t.Helper()
				repo, ok := result.(*ctfv1.Repository)
				require.True(t, ok, "expected *ctfv1.Repository")
				require.Equal(t, repoPath, repo.FilePath)
			},
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			result, err := ParseRepository(tt.repoRef)
			r.NoError(err, "unexpected error: %v", err)
			r.NotNil(result, "expected non-nil result")

			r.Equal(tt.expectedType, result.GetType(), "unexpected repository type")
			tt.validateResult(t, result, tt.repoRef)
		})
	}
}

func TestParseRepositoryErrorCases(t *testing.T) {
	tests := []struct {
		name          string
		repoRef       string
		expectedError string
	}{
		{
			name:          "unknown type",
			repoRef:       "unknown::some-repo",
			expectedError: "unsupported repository type",
		},
		{
			name:          "invalid type format",
			repoRef:       "invalid-type-format::some-repo",
			expectedError: "unsupported repository type",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			result, err := ParseRepository(tt.repoRef)
			r.Error(err, "expected error but got none")
			r.Nil(result, "expected nil result on error")
			r.Contains(err.Error(), tt.expectedError, "unexpected error message")
		})
	}
}

func Test_Ref_RepositoryString_And_Location(t *testing.T) {
	tests := []struct {
		name               string
		reference          string
		expectedRepository string
		expectedLocation   string
	}{
		{
			// Without an explicit prefix the parser fills in the full versioned
			// type, so RepositoryString carries it while Location does not.
			name:               "OCI reference without prefix",
			reference:          "ghcr.io/open-component-model//ocm.software/cli:1.0.0",
			expectedRepository: "OCIRepository/v1::ghcr.io/open-component-model",
			expectedLocation:   "ghcr.io/open-component-model",
		},
		{
			name:               "OCI reference with explicit oci:: prefix",
			reference:          "oci::ghcr.io/open-component-model//ocm.software/cli:1.0.0",
			expectedRepository: "oci::ghcr.io/open-component-model",
			expectedLocation:   "ghcr.io/open-component-model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			ref, err := Parse(tt.reference)
			r.NoError(err)
			r.Equal(tt.expectedRepository, ref.RepositoryString())
			r.Equal(tt.expectedLocation, ref.Location())
			r.NotContains(ref.Location(), "::", "Location must not carry the type prefix")
		})
	}
}

// A repository reference must show the same location as a component reference
// to the same repository: no "<type>::" prefix and no trailing slash.
func Test_RepositoryLocation_MatchesRefLocation(t *testing.T) {
	tests := []struct {
		name             string
		repository       string
		component        string
		expectedLocation string
	}{
		{"OCI with type prefix", "oci::ghcr.io/open-component-model", "oci::ghcr.io/open-component-model//ocm.software/cli", "ghcr.io/open-component-model"},
		{"OCI with trailing slash", "ghcr.io/open-component-model/", "ghcr.io/open-component-model//ocm.software/cli", "ghcr.io/open-component-model"},
		{"CTF with type prefix", "ctf::./transport-archive", "ctf::./transport-archive//ocm.software/cli", "./transport-archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			repo, err := ParseRepository(tt.repository)
			r.NoError(err)
			ref, err := Parse(tt.component)
			r.NoError(err)
			r.Equal(tt.expectedLocation, RepositoryLocation(repo))
			r.Equal(ref.Location(), RepositoryLocation(repo))
		})
	}
}

func Test_Ref_String(t *testing.T) {
	tests := []struct {
		name     string
		ref      Ref
		expected string
	}{
		{
			name: "OCI repository with SubPath, Prefix and Version",
			ref: Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "ghcr.io",
					SubPath: "open-component-model/ocm",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "1.0.0",
			},
			expected: "oci::ghcr.io/open-component-model/ocm/component-descriptors/ocm.software/cli:1.0.0",
		},
		{
			name: "OCI repository without SubPath, empty Prefix and Digest",
			ref: Ref{
				Type: "oci",
				Repository: &ociv1.Repository{
					BaseUrl: "ghcr.io",
				},
				Prefix:    "",
				Component: "ocm.software/cli",
				Digest:    "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			},
			expected: "oci::ghcr.io//ocm.software/cli@sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
		},
		{
			name: "CTF repository with Version and Digest",
			ref: Ref{
				Type: "ctv",
				Repository: &ctfv1.Repository{
					FilePath: "./my-archive.tar",
				},
				Prefix:    "component-descriptors",
				Component: "ocm.software/cli",
				Version:   "1.0.0",
				Digest:    "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
			},
			expected: "ctv::./my-archive.tar/component-descriptors/ocm.software/cli:1.0.0@sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270",
		},
		{
			name: "No type prefix, empty descriptor prefix, only component",
			ref: Ref{
				Repository: &ociv1.Repository{
					BaseUrl: "localhost:5000",
				},
				Prefix:    "",
				Component: "ocm.software/test",
			},
			expected: "localhost:5000//ocm.software/test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.ref.String())
		})
	}
}

// Test_ComponentName_Grammar pins the component-name grammar against the OCI
// repository path grammar. This is syntactic alignment subject to OCM-specific
// restrictions (such as the alphabetic top-level label) and, for storage, the full
// repository-path length; a grammar match alone does not guarantee storage, and the
// reserved "component-descriptors" segment is rejected separately. The grammar and the
// reservation are asserted directly here so the splitter does not swallow the segment.
func Test_ComponentName_Grammar(t *testing.T) {
	cases := []struct {
		name     string
		grammar  bool // matches ComponentRegex
		reserved bool // contains the reserved component-descriptors segment
	}{
		// digit-led and digit-only segments are accepted (letter-first rule dropped)
		{"1password.com/cli", true, false},
		{"acme.org/1", true, false},
		{"acme.org/1foo", true, false},
		{"acme.org/v1/2", true, false},
		{"acme.org/foo", true, false},
		{"acme.org/webshop/backend", true, false},
		{"acme.org/a_b", true, false},
		{"acme.org/a__b", true, false},
		{"acme.org/a-b", true, false},
		{"acme.org/a--b", true, false},
		// OCI-invalid names are rejected (previously passed the schema but failed at the store)
		{"acme.org/foo-", false, false},
		{"acme.org/foo_", false, false},
		{"acme.org/a_-b", false, false},
		{"acme.org/a___b", false, false},
		{"acme-.org/x", false, false},
		{"acme.org/Foo", false, false},
		{"Acme.org/foo", false, false},
		{"acme.org/-foo", false, false},
		// missing alphabetic TLD or missing path
		{"acme/foo", false, false},
		{"acme.org", false, false},
		// the component-descriptors segment is reserved for the storage mapping;
		// it matches the grammar but is rejected by the reservation check
		{"acme.org/component-descriptors/x", true, true},
		{"acme.org/component-descriptors", true, true},
		{"component-descriptors/x", false, true},
		{"acme.org/mycomponent-descriptors", true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.grammar, componentRegex.MatchString(tc.name), "grammar match")
			assert.Equal(t, tc.reserved, reservedComponentSegmentRegex.MatchString(tc.name), "reserved segment")
		})
	}
}

// Test_ComponentName_DigitLed_EndToEnd checks that a digit-led component name
// survives a full parse, matching the relaxed grammar end to end.
func Test_ComponentName_DigitLed_EndToEnd(t *testing.T) {
	for _, name := range []string{"1password.com/cli", "acme.org/1", "acme.org/1foo"} {
		t.Run(name, func(t *testing.T) {
			ref, err := Parse("ctf::/tmp/ctfrepo/component-descriptors/" + name + ":1.0.0")
			require.NoError(t, err)
			require.Equal(t, name, ref.Component)
		})
	}
}

// Test_ComponentName_MaxLength enforces the schema maxLength (255) in Parse: a
// grammatically valid name of exactly 255 characters is accepted, 256 is rejected.
func Test_ComponentName_MaxLength(t *testing.T) {
	// "acme.org/" is 9 characters; pad the single path segment to reach the target length.
	name := func(total int) string {
		return "acme.org/" + strings.Repeat("a", total-len("acme.org/"))
	}

	ref, err := Parse("ctf::/tmp/ctfrepo/component-descriptors/" + name(MaxComponentNameLength) + ":1.0.0")
	require.NoError(t, err)
	require.Len(t, ref.Component, MaxComponentNameLength)

	_, err = Parse("ctf::/tmp/ctfrepo/component-descriptors/" + name(MaxComponentNameLength+1) + ":1.0.0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "must not exceed")
}

// Test_ComponentName_Parse_Rejections exercises the grammar, length, and reserved-segment
// checks through Parse (not just the raw regexes), so removing any of those branches fails here.
func Test_ComponentName_Parse_Rejections(t *testing.T) {
	cases := map[string]string{
		"reserved segment":        "acme.org/component-descriptors",
		"numeric top-level label": "acme.12/foo",
		"malformed separators":    "acme.org/a_-b",
		"uppercase":               "acme.org/Foo",
	}
	for desc, name := range cases {
		t.Run(desc, func(t *testing.T) {
			_, err := Parse("ctf::/tmp/ctfrepo/component-descriptors/" + name + ":1.0.0")
			require.Error(t, err)
		})
	}
}
