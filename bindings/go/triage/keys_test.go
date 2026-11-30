package triage_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// object decodes a JSON object the way the data of a stored finding is decoded.
func object(t *testing.T, document string) map[string]any {
	t.Helper()
	var data map[string]any
	require.NoError(t, json.Unmarshal([]byte(document), &data))
	return data
}

// TestKeyTable has one case per finding type of the key table.
func TestKeyTable(t *testing.T) {
	tests := []struct {
		name        string
		findingType scan.FindingType
		data        string
		key         string
		subject     triage.Subject
		lineage     string
	}{
		{
			name:        "vulnerability with a package URL and an alias",
			findingType: scan.FindingTypeVulnerability,
			data: `{"package_name": "openssl", "package_version": "3.1", "cve": "GHSA-x", "aliases": ["CVE-1"],
				"purl": "pkg:apk/alpine/openssl@3.1?arch=x86_64&distro=3.19#sub/path", "cvss_score": 9.8}`,
			key:     "openssl|3.1|GHSA-x",
			subject: triage.Subject{Keys: []string{"pkg:apk/alpine/openssl", "openssl"}, IDs: []string{"GHSA-x", "CVE-1"}},
			lineage: "openssl|GHSA-x",
		},
		{
			name:        "vulnerability without package URL and version",
			findingType: scan.FindingTypeVulnerability,
			data:        `{"package_name": "libssl", "package_version": null, "cve": "CVE-2024-0001", "purl": null, "aliases": []}`,
			key:         "libssl||CVE-2024-0001",
			subject:     triage.Subject{Keys: []string{"libssl"}, IDs: []string{"CVE-2024-0001"}},
			lineage:     "libssl|CVE-2024-0001",
		},
		{
			name:        "license",
			findingType: triage.FindingTypeLicense,
			data:        `{"package_name": "readline", "package_version": "8.2", "license": {"name": "GPL-3.0-or-later"}}`,
			key:         "readline|8.2|GPL-3.0-or-later",
			subject:     triage.Subject{Keys: []string{"readline"}, IDs: []string{"GPL-3.0-or-later"}},
			lineage:     "readline|GPL-3.0-or-later",
		},
		{
			name:        "ip",
			findingType: triage.FindingTypeIP,
			data: `{"package_name": "busybox", "package_version": null, "license": {"name": "GPL-2.0"},
				"labels": ["strong-copyleft", "export"], "policy_violation": {"name": "No GPL", "id": "7", "url": null}}`,
			key:     "busybox|None|GPL-2.0|export,strong-copyleft|No GPL",
			subject: triage.Subject{Keys: []string{"busybox"}, IDs: []string{"export,strong-copyleft"}},
			lineage: "busybox|export,strong-copyleft",
		},
		{
			name:        "malware",
			findingType: triage.FindingTypeMalware,
			data:        `{"finding": {"content_digest": "sha256:abc", "filename": "bin/sh", "malware": "Eicar", "context": null}, "octets_count": 3}`,
			key:         "sha256:abc|bin/sh|Eicar",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"sha256:abc|bin/sh|Eicar"}},
			lineage:     "sha256:abc|bin/sh|Eicar",
		},
		{
			name:        "osid",
			findingType: triage.FindingTypeOSID,
			data:        `{"osid": {"ID": "debian", "VERSION_ID": "12"}, "os_status": "branchReachedEol"}`,
			key:         "debian",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"debian"}},
			lineage:     "debian",
		},
		{
			name:        "osid without an id, as an image without os-release has it",
			findingType: triage.FindingTypeOSID,
			data:        `{"osid": {"ID": null}, "os_status": "emptyOsId"}`,
			key:         "None",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"None"}},
			lineage:     "None",
		},
		{
			name:        "sast",
			findingType: triage.FindingTypeSAST,
			data:        `{"sast_status": "no-linter", "sub_type": "central-linting"}`,
			key:         "no-linter|central-linting",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"no-linter|central-linting"}},
			lineage:     "no-linter|central-linting",
		},
		{
			name:        "codeql",
			findingType: triage.FindingTypeCodeQL,
			data:        `{"codeql_status": "not-enabled", "repo_url": "github.com/org/repo", "language": "go"}`,
			key:         "not-enabled|github.com/org/repo|go",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"not-enabled|github.com/org/repo|go"}},
			lineage:     "not-enabled|github.com/org/repo|go",
		},
		{
			name:        "ghas",
			findingType: triage.FindingTypeGHAS,
			data:        `{"html_url": "https://github.com/org/repo/security/secret-scanning/1", "secret_type": "t", "resolution": null}`,
			key:         "https://github.com/org/repo/security/secret-scanning/1",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"https://github.com/org/repo/security/secret-scanning/1"}},
			lineage:     "https://github.com/org/repo/security/secret-scanning/1",
		},
		{
			name:        "diki",
			findingType: triage.FindingTypeDiki,
			data:        `{"provider_id": "gardener", "ruleset_id": "disa-kubernetes-stig", "ruleset_version": "v2r1", "rule_id": "242414", "checks": []}`,
			key:         "gardener|disa-kubernetes-stig|242414",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"gardener|disa-kubernetes-stig|242414"}},
			lineage:     "gardener|disa-kubernetes-stig|242414",
		},
		{
			name:        "crypto, an algorithm",
			findingType: triage.FindingTypeCrypto,
			data: `{"standard": "FIPS", "summary": null, "asset": {"asset_type": "algorithm", "names": ["RSA-1024"], "locations": [],
				"properties": {"name": "RSA", "primitive": "pke", "parameter_set_identifier": "1024", "curve": null, "padding": null}}}`,
			key:     "FIPS|algorithm|RSA|pke|1024|None|None",
			subject: triage.Subject{Keys: []string{""}, IDs: []string{"FIPS|algorithm|RSA|pke|1024|None|None"}},
			lineage: "FIPS|algorithm|RSA|pke|1024|None|None",
		},
		{
			name:        "crypto, a certificate",
			findingType: triage.FindingTypeCrypto,
			data: `{"standard": "NCS", "asset": {"asset_type": "certificate",
				"properties": {"kind": "root-ca", "validity_years": 30, "signature_algorithm_ref": "sha1WithRSA", "subject_public_key_ref": null}}}`,
			key:     "NCS|certificate|root-ca|30|sha1WithRSA|None",
			subject: triage.Subject{Keys: []string{""}, IDs: []string{"NCS|certificate|root-ca|30|sha1WithRSA|None"}},
			lineage: "NCS|certificate|root-ca|30|sha1WithRSA|None",
		},
		{
			name:        "crypto, a library",
			findingType: triage.FindingTypeCrypto,
			data: `{"standard": "FIPS", "asset": {"asset_type": "library",
				"properties": {"name": "go", "version": "1.27", "crypto_settings": ["GOFIPS140=v1.0.0", "GODEBUG=fips140=on"]}}}`,
			key:     "FIPS|library|go|1.27|GODEBUG=fips140=on|GOFIPS140=v1.0.0",
			subject: triage.Subject{Keys: []string{""}, IDs: []string{"FIPS|library|go|1.27|GODEBUG=fips140=on|GOFIPS140=v1.0.0"}},
			lineage: "FIPS|library|go|1.27|GODEBUG=fips140=on|GOFIPS140=v1.0.0",
		},
		{
			name:        "crypto, a protocol",
			findingType: triage.FindingTypeCrypto,
			data:        `{"standard": "FIPS", "asset": {"asset_type": "protocol", "properties": {"type": "tls", "version": "1.0"}}}`,
			key:         "FIPS|protocol|tls|1.0",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"FIPS|protocol|tls|1.0"}},
			lineage:     "FIPS|protocol|tls|1.0",
		},
		{
			name:        "crypto, related material",
			findingType: triage.FindingTypeCrypto,
			data: `{"standard": "FIPS", "asset": {"asset_type": "related-crypto-material",
				"properties": {"type": "private-key", "algorithm_ref": "RSA", "curve": null, "size": 1024}}}`,
			key:     "FIPS|related-crypto-material|private-key|RSA|None|1024",
			subject: triage.Subject{Keys: []string{""}, IDs: []string{"FIPS|related-crypto-material|private-key|RSA|None|1024"}},
			lineage: "FIPS|related-crypto-material|private-key|RSA|None|1024",
		},
		{
			name:        "inventory",
			findingType: triage.FindingTypeInventory,
			data:        `{"provider_name": "aws", "resource_kind": "vm", "resource_name": "i-0abc", "summary": "orphan", "attributes": {}}`,
			key:         "aws|vm|i-0abc",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"aws|vm|i-0abc"}},
			lineage:     "aws|vm|i-0abc",
		},
		{
			name:        "falco",
			findingType: triage.FindingTypeFalco,
			data:        `{"subtype": "event-group", "finding": {"group_hash": "f00", "rule": "shell in container"}}`,
			key:         "f00",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"f00"}},
			lineage:     "f00",
		},
		{
			name:        "kyverno",
			findingType: triage.FindingTypeKyverno,
			data:        `{"subtype": "policy-report", "finding": {"group_hash": "ba5", "cluster": "c"}}`,
			key:         "ba5",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"ba5"}},
			lineage:     "ba5",
		},
		{
			name:        "a type that is not known by name",
			findingType: "finding/custom",
			data:        `{"key": "rule-7|main.go", "severity": "HIGH"}`,
			key:         "rule-7|main.go",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{"rule-7|main.go"}},
			lineage:     "rule-7|main.go",
		},
		{
			name:        "a type that is not known by name, without key",
			findingType: "finding/custom",
			data:        `{"severity": "HIGH"}`,
			key:         "",
			subject:     triage.Subject{Keys: []string{""}, IDs: []string{""}},
			lineage:     "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := object(t, tt.data)

			key, err := triage.ObservationKey(tt.findingType, data)
			require.NoError(t, err)
			assert.Equal(t, tt.key, key)

			subject, err := triage.FindingSubject(tt.findingType, data)
			require.NoError(t, err)
			assert.Equal(t, tt.subject, subject)

			lineage, err := triage.LineageSubject(tt.findingType, data)
			require.NoError(t, err)
			assert.Equal(t, tt.lineage, lineage)

			if tt.key == "" {
				return
			}
			// The data of a finding is a selector for it.
			selector, err := triage.RescoringSubject(tt.findingType, data)
			require.NoError(t, err)
			assert.Len(t, selector.Keys, 1)
			assert.True(t, selector.Matches(subject))
		})
	}
}

// TestVulnerabilityKeyIsTheKeyOfTheScanFinding: the key of a vulnerability is one rule,
// the one of the scan library.
func TestVulnerabilityKeyIsTheKeyOfTheScanFinding(t *testing.T) {
	finding := scan.VulnerabilityFinding{PackageName: "a|b", PackageVersion: "1", CVE: "CVE-1"}
	key, err := triage.ObservationKey(scan.FindingTypeVulnerability, map[string]any{
		"package_name": finding.PackageName, "package_version": finding.PackageVersion, "cve": finding.CVE,
	})
	require.NoError(t, err)
	assert.Equal(t, finding.Key(), key)
}

func TestKeyErrors(t *testing.T) {
	tests := []struct {
		name        string
		findingType scan.FindingType
		data        string
		wantErr     string
	}{
		{name: "vulnerability without package name", findingType: scan.FindingTypeVulnerability, data: `{"cve": "CVE-1"}`, wantErr: "without package_name"},
		{name: "vulnerability without id", findingType: scan.FindingTypeVulnerability, data: `{"package_name": "a"}`, wantErr: "without cve"},
		{name: "a member that is not a scalar", findingType: triage.FindingTypeSAST, data: `{"sast_status": {"a": 1}, "sub_type": "x"}`, wantErr: "a key cannot be made of"},
		{name: "labels that are not strings", findingType: triage.FindingTypeIP, data: `{"package_name": "a", "labels": [1]}`, wantErr: "labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := triage.ObservationKey(tt.findingType, object(t, tt.data))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err := triage.FindingSubject(triage.FindingTypeLicense, object(t, `{"package_name": "a"}`))
	require.ErrorContains(t, err, "without license.name")
	_, err = triage.FindingSubject(scan.FindingTypeVulnerability, object(t, `{"package_name": "a", "cve": "CVE-1", "aliases": "CVE-2"}`))
	require.ErrorContains(t, err, "aliases")
}

func TestRescoringSubject(t *testing.T) {
	tests := []struct {
		name        string
		findingType scan.FindingType
		selector    string
		want        triage.Subject
	}{
		{
			name:        "the legacy selector of a vulnerability",
			findingType: scan.FindingTypeVulnerability,
			selector:    `{"package_name": "openssl", "cve": "CVE-1"}`,
			want:        triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-1"}},
		},
		{
			name:        "a vulnerability by package URL: the more precise key is the one kept",
			findingType: scan.FindingTypeVulnerability,
			selector:    `{"package_name": "openssl", "purl": "pkg:apk/alpine/openssl@3.1", "cve": "CVE-1", "aliases": ["GHSA-x", "CVE-1"]}`,
			want:        triage.Subject{Keys: []string{"pkg:apk/alpine/openssl"}, IDs: []string{"CVE-1", "GHSA-x"}},
		},
		{
			name:        "license",
			findingType: triage.FindingTypeLicense,
			selector:    `{"package_name": "readline", "license": {"name": "GPL-3.0"}}`,
			want:        triage.Subject{Keys: []string{"readline"}, IDs: []string{"GPL-3.0"}},
		},
		{
			name:        "ip, with the license former rescorings carry",
			findingType: triage.FindingTypeIP,
			selector:    `{"package_name": "busybox", "license": {"name": "GPL-2.0"}, "labels": ["b", "a"]}`,
			want:        triage.Subject{Keys: []string{"busybox"}, IDs: []string{"a,b"}},
		},
		{
			name:        "malware: the selector is the details of the finding",
			findingType: triage.FindingTypeMalware,
			selector:    `{"filename": "bin/sh", "content_digest": "sha256:abc", "malware": "Eicar", "context": null}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"sha256:abc|bin/sh|Eicar"}},
		},
		{
			name:        "falco: the selector is the group hash",
			findingType: triage.FindingTypeFalco,
			selector:    `{"group_hash": "f00"}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"f00"}},
		},
		{
			name:        "kyverno",
			findingType: triage.FindingTypeKyverno,
			selector:    `{"group_hash": "ba5"}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"ba5"}},
		},
		{
			name:        "osid",
			findingType: triage.FindingTypeOSID,
			selector:    `{"osid": {"ID": "debian"}}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"debian"}},
		},
		{
			name:        "ghas",
			findingType: triage.FindingTypeGHAS,
			selector:    `{"html_url": "https://github.com/x", "resolution": null}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"https://github.com/x"}},
		},
		{
			name:        "sast",
			findingType: triage.FindingTypeSAST,
			selector:    `{"sast_status": "no-linter", "sub_type": "local-linting"}`,
			want:        triage.Subject{Keys: []string{""}, IDs: []string{"no-linter|local-linting"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := triage.RescoringSubject(tt.findingType, object(t, tt.selector))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := triage.RescoringSubject(scan.FindingTypeVulnerability, object(t, `{"cve": "CVE-1"}`))
	require.ErrorContains(t, err, "without package_name")
}

// TestSubjectMatching: a rescoring made in odg-core on a package name and a CVE keeps
// matching when another scanner reports the package by URL and the issue under another
// id with the CVE as an alias.
func TestSubjectMatching(t *testing.T) {
	finding, err := triage.FindingSubject(scan.FindingTypeVulnerability, object(t,
		`{"package_name": "openssl", "package_version": "3.1", "purl": "pkg:apk/alpine/openssl@3.1", "cve": "GHSA-x", "aliases": ["CVE-1"]}`))
	require.NoError(t, err)

	tests := []struct {
		name     string
		selector string
		want     bool
	}{
		{name: "by name and the alias", selector: `{"package_name": "openssl", "cve": "CVE-1"}`, want: true},
		{name: "by name and the id", selector: `{"package_name": "openssl", "cve": "GHSA-x"}`, want: true},
		{name: "by package URL of another version", selector: `{"package_name": "openssl", "purl": "pkg:apk/alpine/openssl@1.1.1", "cve": "CVE-1"}`, want: true},
		{name: "by an alias of the rescoring", selector: `{"package_name": "openssl", "cve": "CVE-9", "aliases": ["GHSA-x"]}`, want: true},
		{name: "another issue", selector: `{"package_name": "openssl", "cve": "CVE-2"}`, want: false},
		{name: "another package", selector: `{"package_name": "libssl", "cve": "CVE-1"}`, want: false},
		{name: "the package of another distribution", selector: `{"package_name": "openssl", "purl": "pkg:deb/debian/openssl@3.1", "cve": "CVE-1"}`, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rescoring, err := triage.RescoringSubject(scan.FindingTypeVulnerability, object(t, tt.selector))
			require.NoError(t, err)
			assert.Equal(t, tt.want, rescoring.Matches(finding))
		})
	}

	assert.False(t, triage.Subject{}.Matches(finding), "a subject without key matches nothing")
}
