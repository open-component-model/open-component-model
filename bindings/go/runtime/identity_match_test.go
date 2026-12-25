package runtime_test

import (
	"testing"

	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestIdentityMatchesPath(t *testing.T) {
	type args struct {
		a runtime.Identity
		b runtime.Identity
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"match on emptiness",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "",
				},
			},
			true,
		},
		{
			"match on equal paths",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "path",
				},
			},
			true,
		},
		{
			"no match on diffing paths",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "different-path",
				},
			},
			false,
		},
		{
			"no match with same base but different subpath",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/different-path",
				},
			},
			false,
		},
		{
			"match based on * pattern",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/*",
				},
			},
			true,
		},
		{
			"no match based on * pattern but different subpath",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path/abc",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/*",
				},
			},
			false,
		},
		{
			"match based on * pattern but different subpath (explicit double *)",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path/abc",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/*/*",
				},
			},
			true,
		},
		{
			"match based on ** pattern across segments",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path/abc",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/**",
				},
			},
			true,
		},
		{
			"match based on ** pattern on a single segment",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/**",
				},
			},
			true,
		},
		{
			"no match based on ** pattern on the base itself",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/**",
				},
			},
			false,
		},
		{
			"no match based on ** pattern on a sibling with the same prefix",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base-other/path",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/**",
				},
			},
			false,
		},
		{
			"match based on * pattern within a segment",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/repo.git",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/repo*",
				},
			},
			true,
		},
		{
			"no match on negated class with ^",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/b",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/[^b]",
				},
			},
			false,
		},
		{
			"match on negated class with ^",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/c",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/[^b]",
				},
			},
			true,
		},
		{
			"match on escaped class bracket followed by ^",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/[^b]",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: `base/\[^b\]`,
				},
			},
			true,
		},
		{
			"no match on malformed pattern",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/[",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/[",
				},
			},
			false,
		},
		{
			"match based on * pattern in middle segment",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "base/path/abc",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "base/*/abc",
				},
			},
			true,
		},
		{
			"pattern trailing slash is ignored",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org/",
				},
			},
			true,
		},
		{
			"path trailing slash is ignored",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org/",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
			},
			true,
		},
		{
			"pattern surrounding slashes are ignored",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "/org/",
				},
			},
			true,
		},
		{
			"path surrounding slashes are ignored",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "/org/",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
			},
			true,
		},
		{
			"pattern of only a slash matches everything",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org/a",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "/",
				},
			},
			true,
		},
		{
			"** pattern still matches across segments",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org/a/b",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org/**",
				},
			},
			true,
		},
		{
			"* pattern still requires a segment below the prefix",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org/*",
				},
			},
			false,
		},
		{
			"pattern trailing slash does not match below the path",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org/a",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: "org/",
				},
			},
			false,
		},
		{
			"escaped trailing slash is trimmed with its backslash",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "org",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: `org\/`,
				},
			},
			true,
		},
		{
			"escaped backslash before a trailing slash is kept",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: `org\`,
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: `org\\/`,
				},
			},
			true,
		},
		{
			"escaped pathprefix pattern ignores path surrounding slashes",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributePath: "/org/a/",
				},
				b: runtime.Identity{
					runtime.IdentityAttributePath: `{org,org/**}`,
				},
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtime.IdentityMatchesPath(tt.args.a, tt.args.b); got != tt.want {
				t.Errorf("IdentityMatchesPath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIdentity_Match(t *testing.T) {
	type args struct {
		o        runtime.Identity
		matchers []runtime.ChainableIdentityMatcher
	}
	tests := []struct {
		name string
		i    runtime.Identity
		args args
		want bool
	}{
		{
			"empty",
			runtime.Identity{},
			args{
				o:        runtime.Identity{},
				matchers: nil,
			},
			true,
		},
		{
			"equality",
			runtime.Identity{
				"key": "value",
			},
			args{
				o: runtime.Identity{
					"key": "value",
				},
				matchers: nil,
			},
			true,
		},
		{
			"match based on * pattern",
			runtime.Identity{
				runtime.IdentityAttributePath: "base/path",
			},
			args{
				o: runtime.Identity{
					runtime.IdentityAttributePath: "base/*",
				},
			},
			true,
		},
		{
			"match based on * pattern but only with equality matcher",
			runtime.Identity{
				runtime.IdentityAttributePath: "base/path",
			},
			args{
				o: runtime.Identity{
					runtime.IdentityAttributePath: "base/*",
				},
				matchers: []runtime.ChainableIdentityMatcher{
					runtime.IdentityMatchingChainFn(runtime.IdentityEqual),
				},
			},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.i.Match(tt.args.o, tt.args.matchers...); got != tt.want {
				t.Errorf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIdentitySubset(t *testing.T) {
	type args struct {
		base runtime.Identity
		sub  runtime.Identity
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"empty subset of empty",
			args{
				sub:  runtime.Identity{},
				base: runtime.Identity{},
			},
			true,
		},
		{
			"empty subset of non-empty",
			args{
				sub: runtime.Identity{},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
			},
			true,
		},
		{
			"non-empty subset of empty",
			args{
				sub: runtime.Identity{
					"key1": "value1",
				},
				base: runtime.Identity{},
			},
			false,
		},
		{
			"exact match",
			args{
				sub: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
			},
			true,
		},
		{
			"proper subset",
			args{
				sub: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
					"key3": "value3",
				},
			},
			true,
		},
		{
			"subset with different value",
			args{
				sub: runtime.Identity{
					"key1": "value1",
					"key2": "different-value",
				},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
			},
			false,
		},
		{
			"subset with extra key",
			args{
				sub: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
					"key3": "value3",
				},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
			},
			false,
		},
		{
			"subset with non-existent key",
			args{
				sub: runtime.Identity{
					"key1": "value1",
					"key3": "value3",
				},
				base: runtime.Identity{
					"key1": "value1",
					"key2": "value2",
				},
			},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtime.IdentitySubset(tt.args.sub, tt.args.base); got != tt.want {
				t.Errorf("IdentitySubset() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIdentityMatchesURL(t *testing.T) {
	type args struct {
		a runtime.Identity
		b runtime.Identity
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"https with explicit port 443 matches https without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePort:     "443",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"http with explicit port 80 matches http without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
					runtime.IdentityAttributeScheme:   "http",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "http",
				},
			},
			true,
		},
		{
			"https with non-default port does not match https without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePort:     "8080",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			false,
		},
		{
			"different schemes do not match",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "http",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			false,
		},
		{
			"different hosts do not match",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "other.com",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			false,
		},
		{
			"both without ports match",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"both with same explicit port match",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "8080",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "8080",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"no scheme but explicit standard port 443 matches no scheme no port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
			},
			true,
		},
		{
			"no scheme but explicit standard port 80 matches no scheme no port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
			},
			true,
		},
		{
			"no scheme but explicit non-standard port does not match no scheme no port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "8443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
			},
			false,
		},
		{
			"no scheme port 443 does not match explicit http scheme",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "http",
				},
			},
			false,
		},
		{
			"explicit ssh scheme on port 443 matches port-only entry (no inferred scheme conflict)",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ssh.github.com",
					runtime.IdentityAttributeScheme:   "ssh",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ssh.github.com",
					runtime.IdentityAttributePort:     "443",
				},
			},
			true,
		},
		{
			"https on explicit port 80 matches port-only entry 80 (no inferred scheme conflict)",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
					runtime.IdentityAttributePort:     "80",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
				},
			},
			true,
		},
		{
			// Inference is one-directional (request-side port only), so a port-less
			// identity does not collapse onto a port-scoped entry. This asymmetry is
			// deliberate: it stops a hostname-only entry and the same host with
			// port 443 from matching both ways, which the credential DAG would
			// reject as a cycle.
			"no scheme no port does not match explicit standard port 443 (one-directional inference)",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "443",
				},
			},
			false,
		},
		{
			"no scheme standard ports 443 and 80 do not match each other",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
				},
			},
			false,
		},
		{
			"no scheme port 443 matches oci scheme without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "oci",
				},
			},
			true,
		},
		{
			"explicit port 443 does not match explicit ssh scheme without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "ssh",
				},
			},
			false,
		},
		{
			"explicit port 80 does not match explicit https scheme without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			false,
		},
		{
			"oci scheme matches https scheme",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "oci",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"empty scheme matches https",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"empty scheme matches http",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "http",
				},
			},
			true,
		},
		{
			"empty scheme with default port matches https",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"empty scheme with default port matches http",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "80",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributeScheme:   "http",
				},
			},
			true,
		},
		{
			"oci scheme with port 443 matches https without port",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "oci",
					runtime.IdentityAttributePort:     "443",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"empty identities match",
			args{
				a: runtime.Identity{},
				b: runtime.Identity{},
			},
			true,
		},
		{
			"https without port matches https with explicit port 443 (reverse)",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePort:     "443",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			true,
		},
		{
			"both have different non-default ports",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "8080",
					runtime.IdentityAttributeScheme:   "https",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
					runtime.IdentityAttributePort:     "9090",
					runtime.IdentityAttributeScheme:   "https",
				},
			},
			false,
		},
		{
			"only hostname, no scheme or port - match",
			args{
				a: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
				b: runtime.Identity{
					runtime.IdentityAttributeHostname: "example.com",
				},
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtime.IdentityMatchesURL(tt.args.a, tt.args.b); got != tt.want {
				t.Errorf("IdentityMatchesURL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIdentity_Match_WithURLMatching(t *testing.T) {
	tests := []struct {
		name string
		i    runtime.Identity
		o    runtime.Identity
		want bool
	}{
		{
			"full URL match with default port normalization",
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePort:     "443",
				runtime.IdentityAttributeScheme:   "https",
			},
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
			},
			true,
		},
		{
			"URL match with additional attributes",
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePort:     "443",
				runtime.IdentityAttributeScheme:   "https",
				"repository":                      "myrepo",
			},
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
				"repository":                      "myrepo",
			},
			true,
		},
		{
			"URL match fails due to different additional attributes",
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
				"repository":                      "myrepo",
			},
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
				"repository":                      "otherrepo",
			},
			false,
		},
		{
			"URL with path pattern matching",
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
				runtime.IdentityAttributePath:     "org/repo",
			},
			runtime.Identity{
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributeScheme:   "https",
				runtime.IdentityAttributePath:     "org/*",
			},
			true,
		},
		{
			// Crux of the well-known-port fix at the full-chain level: a
			// scheme-less host:443 lookup that also carries a path matches a
			// hostname-only entry (no path, no port, no scheme). The port 443
			// infers https for default-port collapsing and the entry's missing
			// path accepts any request path.
			"path-bearing host:443 lookup matches hostname-only entry",
			runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePort:     "443",
				runtime.IdentityAttributePath:     "some-org",
			},
			runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeHostname: "ghcr.io",
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.i.Match(tt.o); got != tt.want {
				t.Errorf("Identity.Match() = %v, want %v", got, tt.want)
			}
		})
	}
}
