package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAssembleFindingData(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		occurrence, advisory []byte
		want                 string
	}{
		"a finding without advisory is what is stored with it": {
			occurrence: []byte(`{"license": {"name": "MIT"}, "package_name": "zlib"}`),
			want:       `{"license": {"name": "MIT"}, "package_name": "zlib"}`,
		},
		"the members of the advisory follow those of the finding": {
			occurrence: []byte(`{"purl": null, "package_name": "zlib"}`),
			advisory:   []byte(`{"cve": "CVE-1", "cvss": {"scope": "U"}, "urls": []}`),
			want:       `{"purl": null, "package_name": "zlib", "cve": "CVE-1", "cvss": {"scope": "U"}, "urls": []}`,
		},
		"an advisory without members adds nothing": {
			occurrence: []byte(`{"package_name": "zlib"}`),
			advisory:   []byte(`{}`),
			want:       `{"package_name": "zlib"}`,
		},
		"a finding that is all advisory": {
			occurrence: []byte(`{}`),
			advisory:   []byte(`{"cve": "CVE-1"}`),
			want:       `{"cve": "CVE-1"}`,
		},
		"neither has a member": {
			occurrence: []byte(`{}`),
			advisory:   []byte(`{}`),
			want:       `{}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, string(assembleFindingData(tc.occurrence, tc.advisory)))
		})
	}
}
