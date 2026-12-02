package legacymodel_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func document(t *testing.T, value any) jsontext.Value {
	t.Helper()
	raw, err := json.Marshal(value, ocmruntime.JSONOptions)
	require.NoError(t, err)
	return raw
}

func reason(t *testing.T, err error) string {
	t.Helper()
	skipped, ok := legacymodel.AsSkipError(err)
	require.True(t, ok, "the entry is refused with a reason, got: %v", err)
	return skipped.Reason
}

var created = time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

// usage is an entry about one image of a component version.
func usage(t *testing.T, datatype, datasource string, data any) legacymodel.Entry {
	t.Helper()
	return legacymodel.Entry{
		ID: "0123456789abcdef0123456789abcdef", Type: datatype, Datasource: datasource,
		ComponentName: "example.org/app", ComponentVersion: "1.2.0", ArtefactKind: "resource",
		ArtefactName: "image", ArtefactVersion: "1.2.0", ArtefactType: "ociImage",
		Data: document(t, data), CreationDate: created,
	}
}

func TestResource(t *testing.T) {
	tests := []struct {
		name     string
		kind     string
		extra    string
		wantKind string
		wantSkip string
	}{
		{name: "a resource", kind: "resource", wantKind: scan.KindResource},
		{name: "a source", kind: "source", wantKind: scan.KindSource},
		{name: "something that runs", kind: "runtime", wantKind: scan.KindRuntime},
		{name: "no kind is a resource", kind: "", wantKind: scan.KindResource},
		{name: "the kind that names none is a resource", kind: "artefact", wantKind: scan.KindResource},
		{name: "a kind the service does not have", kind: "cluster", wantSkip: legacymodel.ReasonUnknownKind},
		{name: "an extra identity that is no object of strings", kind: "resource", extra: `{"os": 1}`, wantSkip: legacymodel.ReasonExtraIdentity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := usage(t, "finding/vulnerability", "bdba", map[string]any{})
			entry.ArtefactKind = tt.kind
			entry.ExtraIdentity = jsontext.Value(tt.extra)
			resource, err := entry.Resource()
			if tt.wantSkip != "" {
				require.Equal(t, tt.wantSkip, reason(t, err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, scan.Resource{
				ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "image", Version: "1.2.0", Type: "ociImage", Kind: tt.wantKind,
			}, resource)
		})
	}

	t.Run("the extra identity is kept, an empty or absent one is none", func(t *testing.T) {
		entry := usage(t, "finding/vulnerability", "bdba", map[string]any{})
		for _, none := range []string{"", "null", "{}"} {
			entry.ExtraIdentity = jsontext.Value(none)
			resource, err := entry.Resource()
			require.NoError(t, err)
			require.Nil(t, resource.ExtraIdentity, none)
		}
		entry.ExtraIdentity = jsontext.Value(`{"os": "linux", "architecture": "arm64"}`)
		resource, err := entry.Resource()
		require.NoError(t, err)
		require.Equal(t, map[string]string{"os": "linux", "architecture": "arm64"}, resource.ExtraIdentity)
	})
}

func TestTimes(t *testing.T) {
	tests := []struct {
		name        string
		column      time.Time
		meta        string
		wantCreated time.Time
		wantUpdated time.Time
	}{
		{
			name:   "the column and a later update",
			column: created, meta: `{"creation_date": "2024-05-01T12:00:00", "last_update": "2024-06-01T08:30:00.250000"}`,
			wantCreated: created, wantUpdated: time.Date(2024, 6, 1, 8, 30, 0, 250_000_000, time.UTC),
		},
		{
			name:        "without a column the member, and a time with offset",
			meta:        `{"creation_date": "2024-05-01T14:00:00+02:00", "last_update": "2024-05-02 00:00:00+00:00"}`,
			wantCreated: created, wantUpdated: time.Date(2024, 5, 2, 0, 0, 0, 0, time.UTC),
		},
		{name: "no update", column: created, meta: `{}`, wantCreated: created, wantUpdated: created},
		{name: "an update before the creation does not count", column: created, meta: `{"last_update": "2023-01-01"}`, wantCreated: created, wantUpdated: created},
		{name: "an update that is no time does not count", column: created, meta: `{"last_update": "yesterday"}`, wantCreated: created, wantUpdated: created},
		{name: "a meta that is no object", column: created, meta: `[]`, wantCreated: created, wantUpdated: created},
		{name: "no time at all", meta: `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := legacymodel.Entry{CreationDate: tt.column, Meta: jsontext.Value(tt.meta)}
			assert.True(t, tt.wantCreated.Equal(entry.Created()), "created %s", entry.Created())
			assert.True(t, tt.wantUpdated.Equal(entry.Updated()), "updated %s", entry.Updated())
		})
	}
}

func TestFinding(t *testing.T) {
	vulnerability := map[string]any{
		"severity": "HIGH", "package_name": "openssl", "package_version": "1.1.1", "cve": "CVE-2024-0001", "cvss_score": 7.5,
	}
	malware := map[string]any{
		"severity": "BLOCKER", "finding": map[string]any{"filename": "bin/x", "content_digest": "sha256:aa", "malware": "Eicar", "context": nil},
		"octets_count": 10, "scan_duration_seconds": 0.5, "clamav_version": nil, "signature_version": nil, "freshclam_timestamp": nil,
	}

	t.Run("a vulnerability keeps its data, its severity included, and the times of its row", func(t *testing.T) {
		entry := usage(t, "finding/vulnerability", "bdba", vulnerability)
		entry.Meta = jsontext.Value(`{"last_update": "2024-06-01T00:00:00"}`)
		entry.DiscoveryDate = time.Date(2024, 4, 20, 0, 0, 0, 0, time.UTC)
		finding, err := entry.Finding()
		require.NoError(t, err)
		require.Equal(t, scan.FindingTypeVulnerability, finding.Type)
		require.Equal(t, "bdba", finding.Datasource)
		require.Equal(t, vulnerability, finding.Data)
		require.Equal(t, "openssl|1.1.1|CVE-2024-0001", finding.Key)
		require.Equal(t, "image", finding.Resource.Name)
		require.True(t, created.Equal(finding.FirstSeenAt))
		require.True(t, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC).Equal(finding.LastSeenAt))
		require.True(t, entry.DiscoveryDate.Equal(finding.DiscoveredAt))
	})

	t.Run("without a discovery date a finding was discovered the day its row was created", func(t *testing.T) {
		entry := usage(t, "finding/vulnerability", "bdba", vulnerability)
		finding, err := entry.Finding()
		require.NoError(t, err)
		require.True(t, time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC).Equal(finding.DiscoveredAt))
	})

	t.Run("a finding of another type is categorised by its severity and keyed by triage", func(t *testing.T) {
		entry := usage(t, "finding/malware", "clamav", malware)
		finding, err := entry.Finding()
		require.NoError(t, err)
		require.Equal(t, triage.FindingTypeMalware, finding.Type)
		require.Equal(t, "sha256:aa|bin/x|Eicar", finding.Key)
		require.Equal(t, "BLOCKER", finding.Data["severity"])
	})

	tests := []struct {
		name     string
		datatype string
		change   func(*legacymodel.Entry)
		data     any
		want     string
	}{
		{
			name: "a vulnerability with neither score nor severity", datatype: "finding/vulnerability",
			data: map[string]any{"package_name": "openssl", "package_version": "1.1.1", "cve": "CVE-2024-0001"}, want: legacymodel.ReasonNotCategorisable,
		},
		{
			name: "a finding of another type without severity", datatype: "finding/malware",
			data: map[string]any{"finding": map[string]any{"filename": "bin/x", "content_digest": "sha256:aa", "malware": "Eicar"}}, want: legacymodel.ReasonNotCategorisable,
		},
		{
			name: "a vulnerability without what its key is made of", datatype: "finding/vulnerability",
			data: map[string]any{"severity": "HIGH", "package_name": "openssl"}, want: legacymodel.ReasonFinding,
		},
		{name: "data that is no object", datatype: "finding/vulnerability", data: []any{}, want: legacymodel.ReasonData},
		{
			name: "no datasource", datatype: "finding/vulnerability", data: vulnerability,
			change: func(e *legacymodel.Entry) { e.Datasource = "" }, want: legacymodel.ReasonNoDatasource,
		},
		{
			name: "an unknown kind of artefact", datatype: "finding/vulnerability", data: vulnerability,
			change: func(e *legacymodel.Entry) { e.ArtefactKind = "cluster" }, want: legacymodel.ReasonUnknownKind,
		},
	}
	for _, tt := range tests {
		t.Run("refused: "+tt.name, func(t *testing.T) {
			entry := usage(t, tt.datatype, "bdba", tt.data)
			if tt.change != nil {
				tt.change(&entry)
			}
			_, err := entry.Finding()
			require.Equal(t, tt.want, reason(t, err))
		})
	}

	t.Run("an entry of another type is no finding", func(t *testing.T) {
		entry := usage(t, "structure_info", "bdba", map[string]any{})
		_, err := entry.Finding()
		require.Error(t, err)
		_, isSkipped := legacymodel.AsSkipError(err)
		require.False(t, isSkipped)
	})
}

func TestScanInfo(t *testing.T) {
	entry := usage(t, legacymodel.TypeArtefactScanInfo, "bdba", map[string]any{"report_url": "https://bdba.example.org/1"})
	entry.Meta = jsontext.Value(`{"last_update": "2024-07-01T10:00:00"}`)
	info, err := entry.ScanInfo()
	require.NoError(t, err)
	require.Equal(t, "bdba", info.Scanner)
	require.Equal(t, "image", info.Resource.Name)
	require.True(t, time.Date(2024, 7, 1, 10, 0, 0, 0, time.UTC).Equal(info.At))
	require.JSONEq(t, `{"report_url": "https://bdba.example.org/1"}`, string(info.Details))

	entry.Data = jsontext.Value(`null`)
	info, err = entry.ScanInfo()
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(info.Details))

	entry.Data = jsontext.Value(`[1]`)
	_, err = entry.ScanInfo()
	require.Equal(t, legacymodel.ReasonData, reason(t, err))

	entry = usage(t, legacymodel.TypeArtefactScanInfo, "bdba", map[string]any{})
	entry.CreationDate = time.Time{}
	_, err = entry.ScanInfo()
	require.Equal(t, legacymodel.ReasonNoTimestamp, reason(t, err))
}

// rescoring is the data of a rescoring of a vulnerability.
func rescoring(change func(data map[string]any)) map[string]any {
	data := map[string]any{
		"finding":         map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"},
		"referenced_type": "finding/vulnerability",
		"severity":        "MEDIUM",
		"user":            map[string]any{"username": "jane", "type": "user"},
		"matching_rules":  []any{"custom-rescoring"},
		"comment":         "not reachable",
	}
	if change != nil {
		change(data)
	}
	return data
}

func TestRescoringScope(t *testing.T) {
	tests := []struct {
		name   string
		change func(*legacymodel.Entry)
		want   triage.RescoringScope
		// extra is the extra identity the rescoring is stored with.
		extra   map[string]string
		widened bool
	}{
		{
			name: "without component: everywhere",
			change: func(e *legacymodel.Entry) {
				*e = legacymodel.Entry{ID: e.ID, Type: e.Type, Datasource: e.Datasource, Data: e.Data, CreationDate: e.CreationDate}
			},
			want: triage.RescoringScope{Scope: triage.ScopeGlobal},
		},
		{
			name: "without artefact name: the component",
			change: func(e *legacymodel.Entry) {
				e.ComponentVersion, e.ArtefactKind, e.ArtefactName, e.ArtefactVersion, e.ArtefactType = "", "", "", "", ""
			},
			want: triage.RescoringScope{Scope: triage.ScopeComponent, ComponentName: "example.org/app"},
		},
		{
			name:   "without artefact version: the artefact, of its kind",
			change: func(e *legacymodel.Entry) { e.ComponentVersion, e.ArtefactVersion = "", "" },
			want:   triage.RescoringScope{Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "image", Kind: scan.KindResource},
		},
		{
			name: "the artefact with an extra identity, whose version does not count",
			change: func(e *legacymodel.Entry) {
				e.ComponentVersion, e.ArtefactVersion, e.ArtefactKind = "", "", "source"
				e.ExtraIdentity = jsontext.Value(`{"os": "linux", "version": "1.2.0"}`)
			},
			want:  triage.RescoringScope{Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "image", ExtraIdentityKey: "os:linux", Kind: scan.KindSource},
			extra: map[string]string{"os": "linux", "version": "1.2.0"},
		},
		{
			name: "with everything: the one usage",
			want: triage.RescoringScope{
				Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "image", ResourceVersion: "1.2.0",
				ComponentVersion: "1.2.0", Kind: scan.KindResource,
			},
		},
		{
			name:   "an entry that names no kind applies to any",
			change: func(e *legacymodel.Entry) { e.ArtefactKind = "" },
			want: triage.RescoringScope{
				Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "image", ResourceVersion: "1.2.0", ComponentVersion: "1.2.0",
			},
		},
		{
			name:    "a component version on a wider scope is not kept",
			change:  func(e *legacymodel.Entry) { e.ArtefactVersion = "" },
			want:    triage.RescoringScope{Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "image", Kind: scan.KindResource},
			widened: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := usage(t, legacymodel.TypeRescoring, "delivery-dashboard", rescoring(nil))
			if tt.change != nil {
				tt.change(&entry)
			}
			got, err := entry.Rescoring()
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Scope)
			require.NoError(t, got.Scope.Validate())
			require.Equal(t, tt.extra, got.ExtraIdentity)
			// What the store checks when the rescoring is created.
			require.Equal(t, got.Scope.ExtraIdentityKey, scan.NormaliseExtraIdentity(got.ExtraIdentity, true))
			require.Equal(t, tt.widened, got.Widened)
		})
	}
}

func TestRescoring(t *testing.T) {
	t.Run("what it says", func(t *testing.T) {
		entry := usage(t, legacymodel.TypeRescoring, "delivery-dashboard", rescoring(func(data map[string]any) {
			data["allowed_processing_time"] = "2592000s"
			data["due_date"] = "2024-09-01"
		}))
		got, err := entry.Rescoring()
		require.NoError(t, err)
		require.Equal(t, scan.FindingTypeVulnerability, got.FindingType)
		require.Equal(t, triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-0001"}}, got.Subject)
		require.Equal(t, map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"}, got.Selector)
		require.Equal(t, "MEDIUM", got.Severity)
		require.Equal(t, "not reachable", got.Comment)
		require.Equal(t, []string{"custom-rescoring"}, got.MatchingRules)
		require.JSONEq(t, `{"username": "jane", "type": "user"}`, string(got.Author))
		require.True(t, created.Equal(got.CreatedAt))
		require.NotNil(t, got.AllowedProcessingTime)
		require.Equal(t, 30*24*time.Hour, *got.AllowedProcessingTime)
		require.NotNil(t, got.DueDate)
		require.True(t, time.Date(2024, 9, 1, 0, 0, 0, 0, time.UTC).Equal(*got.DueDate))

		decision := got.Decision()
		require.Equal(t, entry.ID, decision.ID)
		require.Equal(t, got.Scope, decision.Scope)
		require.Equal(t, got.Subject, decision.Subject)
		require.True(t, decision.CreatedAt.Equal(created))
	})

	t.Run("no allowed processing time, also when it says input", func(t *testing.T) {
		for _, allowed := range []any{nil, "input", ""} {
			entry := usage(t, legacymodel.TypeRescoring, "delivery-dashboard", rescoring(func(data map[string]any) {
				data["allowed_processing_time"] = allowed
				data["comment"] = nil
				data["matching_rules"] = nil
				data["user"] = nil
			}))
			got, err := entry.Rescoring()
			require.NoError(t, err)
			require.Nil(t, got.AllowedProcessingTime)
			require.Nil(t, got.DueDate)
			require.Empty(t, got.Comment)
			require.Empty(t, got.MatchingRules)
			require.JSONEq(t, `{}`, string(got.Author))
		}
	})

	t.Run("the referenced type of the column when the data names none", func(t *testing.T) {
		entry := usage(t, legacymodel.TypeRescoring, "delivery-dashboard", rescoring(func(data map[string]any) {
			delete(data, "referenced_type")
			data["finding"] = map[string]any{"filename": "bin/x", "content_digest": "sha256:aa", "malware": "Eicar", "context": nil}
		}))
		entry.ReferencedType = "finding/malware"
		got, err := entry.Rescoring()
		require.NoError(t, err)
		require.Equal(t, triage.FindingTypeMalware, got.FindingType)
		require.Equal(t, triage.Subject{Keys: []string{""}, IDs: []string{"sha256:aa|bin/x|Eicar"}}, got.Subject)
	})

	tests := []struct {
		name   string
		change func(data map[string]any)
		entry  func(*legacymodel.Entry)
		want   string
	}{
		{name: "no referenced type", change: func(d map[string]any) { delete(d, "referenced_type") }, want: legacymodel.ReasonNoReferencedType},
		{name: "no severity", change: func(d map[string]any) { d["severity"] = nil }, want: legacymodel.ReasonNoSeverity},
		{name: "no reduced finding", change: func(d map[string]any) { d["finding"] = "CVE-2024-0001" }, want: legacymodel.ReasonSelector},
		{name: "a reduced finding that names none", change: func(d map[string]any) { d["finding"] = map[string]any{"package_name": "openssl"} }, want: legacymodel.ReasonSelector},
		{name: "an allowed processing time that is none", change: func(d map[string]any) { d["allowed_processing_time"] = "soon" }, want: legacymodel.ReasonProcessingTime},
		{name: "a due date that is none", change: func(d map[string]any) { d["due_date"] = "next week" }, want: legacymodel.ReasonDueDate},
		{name: "an unknown kind of artefact", entry: func(e *legacymodel.Entry) { e.ArtefactKind = "cluster" }, want: legacymodel.ReasonUnknownKind},
		{name: "data that is no object", entry: func(e *legacymodel.Entry) { e.Data = jsontext.Value(`"x"`) }, want: legacymodel.ReasonData},
	}
	for _, tt := range tests {
		t.Run("refused: "+tt.name, func(t *testing.T) {
			entry := usage(t, legacymodel.TypeRescoring, "delivery-dashboard", rescoring(tt.change))
			if tt.entry != nil {
				tt.entry(&entry)
			}
			_, err := entry.Rescoring()
			require.Equal(t, tt.want, reason(t, err))
		})
	}
}

// TestKey pins the keys of entries: they are what the ids of stored entries are made
// of, and an id that changed would store an entry a second time.
func TestKey(t *testing.T) {
	tests := []struct {
		name     string
		datatype string
		data     any
		change   func(*legacymodel.Entry)
		want     string
	}{
		{
			name: "package information: package name and version", datatype: legacymodel.TypeStructureInfo,
			data: map[string]any{"package_name": "openssl", "package_version": nil, "licenses": []any{}},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|structure_info|openssl|None",
		},
		{
			name: "responsibles: the type they are for", datatype: legacymodel.TypeResponsibles,
			data: map[string]any{"referenced_type": "finding/vulnerability"},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|meta/responsibles|finding/vulnerability",
		},
		{
			name: "a crypto asset: its type and its properties", datatype: legacymodel.TypeCryptoAsset,
			data: map[string]any{"asset_type": "certificate", "names": []any{"x"}, "properties": map[string]any{
				"kind": "root-ca", "validity_years": 10, "signature_algorithm_ref": nil, "subject_public_key_ref": "rsa-2048",
			}},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|crypto_asset|certificate|root-ca|10|None|rsa-2048",
		},
		{
			name: "a crypto library: its settings in order", datatype: legacymodel.TypeCryptoAsset,
			data: map[string]any{"asset_type": "library", "properties": map[string]any{"name": "go", "version": "1.26", "crypto_settings": []any{"b=2", "a=1"}}},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|crypto_asset|library|go|1.26|a=1|b=2",
		},
		{
			name: "a licence writeback", datatype: legacymodel.TypeScannerWriteback,
			data: map[string]any{"sub_type": "license", "package_name": "openssl", "package_version": "3", "license_from": "GPL", "license_to": nil},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|meta/scanner_writeback|license|openssl|3|GPL|None",
		},
		{
			name: "a package version writeback", datatype: legacymodel.TypeScannerWriteback,
			data: map[string]any{"sub_type": "package-version", "package_name": "openssl", "package_version_from": nil, "package_version_to": "3.1"},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|meta/scanner_writeback|package-version|openssl|None|3.1",
		},
		{
			name: "a type without class: the member key", datatype: "custom/thing", data: map[string]any{"key": "k1"},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|custom/thing|k1",
		},
		{
			name: "a type without class and key is one entry per artefact", datatype: "meta/uuid", data: map[string]any{"uuid4": "x"},
			want: "example.org/app|1.2.0|image|1.2.0|ociImage||resource||bdba|meta/uuid|None",
		},
		{
			name: "coordinates that are not there, and an extra identity", datatype: "meta/uuid", data: map[string]any{},
			change: func(e *legacymodel.Entry) {
				e.ComponentVersion, e.ArtefactKind, e.ArtefactVersion = "", "", ""
				e.ExtraIdentity = jsontext.Value(`{"os": "linux", "architecture": "arm64"}`)
			},
			want: "example.org/app|None|image|None|ociImage|architecture:arm64_os:linux|None||bdba|meta/uuid|None",
		},
	}
	seen := map[string]string{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := usage(t, tt.datatype, "bdba", tt.data)
			if tt.change != nil {
				tt.change(&entry)
			}
			key, err := entry.Key()
			require.NoError(t, err)
			require.Equal(t, tt.want, key)

			id, err := entry.MetadataID()
			require.NoError(t, err)
			require.Len(t, id, 64)
			require.NotContains(t, seen, id, "another key gives another id")
			seen[id] = tt.name

			again, err := entry.MetadataID()
			require.NoError(t, err)
			require.Equal(t, id, again)
		})
	}
}

func TestArtefact(t *testing.T) {
	entry := usage(t, "meta/uuid", "bdba", map[string]any{})
	entry.ComponentVersion = ""
	entry.ExtraIdentity = jsontext.Value(`{"os":"linux"}`)
	artefact, err := entry.Artefact()
	require.NoError(t, err)
	require.JSONEq(t, `{
		"component_name": "example.org/app", "component_version": null, "artefact_kind": "resource",
		"artefact": {"artefact_name": "image", "artefact_version": "1.2.0", "artefact_type": "ociImage", "artefact_extra_id": {"os": "linux"}}
	}`, string(artefact))
}

// TestStorable pins what is refused because a column of type jsonb cannot hold it.
func TestStorable(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		refused bool
	}{
		{name: "plain data", data: `{"package_name": "openssl"}`},
		{name: "a NUL character in a text", data: `{"package_name": "lib\u0000ssl"}`, refused: true},
		{name: "a NUL character in a name", data: `{"a\u0000": 1}`, refused: true},
		{name: "a NUL character deep inside", data: `{"licenses": [{"name": ["x", "y\u0000"]}]}`, refused: true},
		{name: "the escape written out as text is no NUL character", data: `{"note": "written as \\u0000"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := usage(t, "structure_info", "bdba", map[string]any{})
			entry.Data = jsontext.Value(tt.data)
			err := entry.Storable()
			if !tt.refused {
				require.NoError(t, err)
				return
			}
			require.Equal(t, legacymodel.ReasonNUL, reason(t, err))

			// Every mapping refuses it for the same reason.
			entry.Type = "finding/vulnerability"
			_, err = entry.Finding()
			require.Equal(t, legacymodel.ReasonNUL, reason(t, err))
			entry.Type = legacymodel.TypeRescoring
			_, err = entry.Rescoring()
			require.Equal(t, legacymodel.ReasonNUL, reason(t, err))
			_, err = entry.ScanInfo()
			require.Equal(t, legacymodel.ReasonNUL, reason(t, err))
		})
	}

	entry := usage(t, "structure_info", "bdba", map[string]any{})
	entry.Meta = jsontext.Value(`{"responsibles": "\u0000"}`)
	require.Equal(t, legacymodel.ReasonNUL, reason(t, entry.Storable()))
	entry.Meta, entry.ExtraIdentity = nil, jsontext.Value(`{"os": "\u0000"}`)
	require.Equal(t, legacymodel.ReasonNUL, reason(t, entry.Storable()))
}

func TestScope(t *testing.T) {
	require.True(t, legacymodel.IsFinding("finding/vulnerability"))
	require.False(t, legacymodel.IsFinding("rescorings"))
	require.Equal(t, triage.ScopeGlobal, (&legacymodel.Entry{}).Scope())
	require.Equal(t, triage.ScopeComponent, (&legacymodel.Entry{ComponentName: "c"}).Scope())
	require.Equal(t, triage.ScopeArtefact, (&legacymodel.Entry{ComponentName: "c", ArtefactName: "a"}).Scope())
	require.Equal(t, triage.ScopeSingle, (&legacymodel.Entry{ComponentName: "c", ArtefactName: "a", ArtefactVersion: "1"}).Scope())
}
