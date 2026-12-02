package importer_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacytest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestMain(m *testing.M) {
	storetest.Main(m)
}

// wait bounds one run of an import in a test.
const wait = 5 * time.Minute

const day = 24 * time.Hour

// malwareConfig makes malware a finding type of the policy of the tests: categorised by
// the severity in the data, as every type but vulnerabilities is.
const malwareConfig = `
- type: finding/malware
  categorisations:
    - id: NONE
      display_name: None
      value: 0
      rescoring: manual
    - id: BLOCKER
      display_name: Blocker
      value: 16
      allowed_processing_time: 7
      rescoring: manual
`

// newTarget returns a database of the service with a triage policy in force that knows
// vulnerabilities and malware.
func newTarget(tb testing.TB) *storetest.DB {
	tb.Helper()
	db := storetest.New(tb)
	// As a process of the service does when it starts, before it writes anything.
	require.NoError(tb, db.Store.EnsurePartitions(tb.Context()))
	more, err := triage.Load(strings.NewReader(malwareConfig))
	require.NoError(tb, err)
	policy, err := triage.NewPolicy(append(triage.DefaultConfig(), more...), nil)
	require.NoError(tb, err)
	_, err = db.Store.EnsureTriagePolicy(tb.Context(), policy, "test")
	require.NoError(tb, err)
	return db
}

var owners atomic.Int64

// run runs an import as a process of its own does: with a connection of its own to the
// legacy database and under a name of its own.
func run(tb testing.TB, ctx context.Context, db *storetest.DB, legacy *legacytest.DB, change func(*importer.Options)) (*importer.Report, error) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	source, err := importer.OpenSource(ctx, legacy.URL(true), nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(tb, source.Close(closeCtx))
	}()
	o := importer.Options{Store: db.Store, Source: source, Owner: fmt.Sprintf("test/%d", owners.Add(1))}
	if change != nil {
		change(&o)
	}
	return importer.Run(ctx, o)
}

// tables are the tables of the service an import can write, and a few it must not.
var tables = []string{
	"artifacts", "artifact_scans", "artifact_sboms", "resources", "findings", "finding_lineage", "rescorings", "assessments",
	"external_assessments", "scans", "scans_default", "events", "events_default", "legacy_metadata", "operations", "scan_tasks",
	"scan_policies", "summary_marks", "triage_policies",
}

// snapshot counts the rows of every table.
func snapshot(t *testing.T, db *storetest.DB) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	for _, table := range tables {
		counts[table] = storetest.Value[int64](t, db, `SELECT count(*) FROM `+table)
	}
	return counts
}

func count(t *testing.T, db *storetest.DB, sql string, args ...any) int64 {
	t.Helper()
	return storetest.Value[int64](t, db, sql, args...)
}

// operation returns the newest import operation.
func operation(t *testing.T, db *storetest.DB) store.Operation {
	t.Helper()
	operations, _, err := db.Store.ListOperations(t.Context(),
		store.OperationFilter{Kinds: []store.OperationKind{store.OperationLegacyImport}}, store.Page{Size: 1})
	require.NoError(t, err)
	require.Len(t, operations, 1)
	return operations[0]
}

// expire makes the lease of every running import run out, as time does when the process
// that held it is gone.
func expire(t *testing.T, db *storetest.DB) {
	t.Helper()
	db.Exec(t, `UPDATE operations SET lease_expires_at = now() - interval '1 hour' WHERE kind = 'legacy_import' AND state = 'running'`)
}

func vulnerability(cve string, score float64, severity string) map[string]any {
	return map[string]any{
		"severity": severity, "package_name": "openssl", "package_version": "1.1.1", "cve": cve, "cvss_score": score,
		"summary": "a flaw", "urls": []any{"https://nvd.nist.gov/vuln/detail/" + cve},
		"base_url": "https://bdba.example.org", "report_url": "https://bdba.example.org/products/1", "product_id": 1, "group_id": 2,
	}
}

func malware(file string, severity any) map[string]any {
	data := map[string]any{
		"finding":      map[string]any{"filename": file, "content_digest": "sha256:aa", "malware": "Eicar-Test", "context": nil},
		"octets_count": 1024, "scan_duration_seconds": 1.5, "clamav_version": "1.4", "signature_version": 27000, "freshclam_timestamp": nil,
	}
	if severity != nil {
		data["severity"] = severity
	}
	return data
}

func rescoringOf(finding map[string]any, referenced, severity, user string) map[string]any {
	return map[string]any{
		"finding": finding, "referenced_type": referenced, "severity": severity,
		"user": map[string]any{"username": user, "type": "user"}, "matching_rules": []any{"custom-rescoring"},
		"comment": "decided by " + user,
	}
}

// image is the usage most rows of the tests are about.
func image(row legacytest.Row) legacytest.Row {
	row.ComponentName, row.ComponentVersion = "example.org/app", "1.2.0"
	row.ArtefactKind, row.ArtefactName, row.ArtefactVersion, row.ArtefactType = "resource", "image", "1.2.0", "ociImage"
	row.ExtraID = map[string]string{"os": "linux"}
	return row
}

func Test_Integration_Import(t *testing.T) {
	db, legacy := newTarget(t), legacytest.New(t)
	now := db.Now(t).Truncate(time.Second)
	at := func(daysAgo int) time.Time { return now.Add(-time.Duration(daysAgo) * day) }
	openssl := func(cve string) map[string]any { return map[string]any{"package_name": "openssl", "cve": cve} }
	dashboard := func(row legacytest.Row, daysAgo int, data map[string]any) legacytest.Row {
		row.Type, row.Datasource, row.CreatedAt, row.Data = "rescorings", "delivery-dashboard", at(daysAgo), data
		return row
	}

	legacy.Insert(t,
		// Findings of the image, with every time a row can carry.
		image(legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0001", 7.5, "HIGH"),
			CreatedAt: at(100), UpdatedAt: at(10), DiscoveryDate: at(120).Truncate(day), AllowedProcessingTime: "2592000s",
		}),
		image(legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0002", 9.8, "CRITICAL"),
			CreatedAt: at(90),
		}),
		// As the BDBA extension wrote them: without component version.
		legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0003", 5.0, "MEDIUM"),
			ComponentName: "example.org/app", ArtefactKind: "resource", ArtefactName: "image", ArtefactVersion: "1.2.0", ArtefactType: "ociImage",
			CreatedAt: at(80),
		},
		// A source and something that runs, with a finding type that is categorised by its severity.
		legacytest.Row{
			Type: "finding/malware", Datasource: "clamav", Data: malware("src/x.bin", "BLOCKER"),
			ComponentName: "example.org/app", ComponentVersion: "1.2.0", ArtefactKind: "source", ArtefactName: "sources", ArtefactVersion: "1.2.0", ArtefactType: "git",
			CreatedAt: at(70),
		},
		legacytest.Row{
			Type: "finding/malware", Datasource: "clamav", Data: malware("bin/y", "BLOCKER"),
			ArtefactKind: "runtime", ArtefactName: "cluster-a", ArtefactType: "runtime", CreatedAt: at(60),
		},
		// What is left out.
		image(legacytest.Row{Type: "finding/malware", Datasource: "clamav", Data: malware("bin/z", nil), CreatedAt: at(50)}),
		image(legacytest.Row{Type: "finding/vulnerability", Datasource: "bdba", Data: map[string]any{"severity": "HIGH", "package_name": "zlib"}, CreatedAt: at(50)}),
		legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0009", 5.0, "MEDIUM"),
			ComponentName: "example.org/app", ArtefactKind: "cluster", ArtefactName: "image", CreatedAt: at(50),
		},
		image(legacytest.Row{Type: "compliance/snapshots", Datasource: "artefact-enumerator", Data: map[string]any{"state": []any{}}, CreatedAt: at(50)}),
		// A text the service cannot keep: a column of type json holds it, one of type jsonb does not.
		image(legacytest.Row{
			Type: "structure_info", Datasource: "bdba", CreatedAt: at(50),
			Data: map[string]any{"package_name": "lib\x00ssl", "package_version": "1", "licenses": []any{}, "filesystem_paths": []any{}},
		}),
		// Scan information and something the service only keeps.
		image(legacytest.Row{
			Type: "meta/artefact_scan_info", Datasource: "bdba", Data: map[string]any{"report_url": "https://bdba.example.org/products/1"},
			CreatedAt: at(100), UpdatedAt: at(10),
		}),
		image(legacytest.Row{
			Type: "meta/responsibles", Datasource: "responsibles", CreatedAt: at(40),
			Data: map[string]any{"referenced_type": "finding/vulnerability", "responsibles": []any{map[string]any{"identifiers": []any{}}}},
		}),
		// Rescorings of every scope.
		dashboard(legacytest.Row{}, 5, rescoringOf(openssl("CVE-2024-0001"), "finding/vulnerability", "NONE", "global")),
		dashboard(legacytest.Row{ComponentName: "example.org/app"}, 6, rescoringOf(openssl("CVE-2024-0002"), "finding/vulnerability", "MEDIUM", "component")),
		dashboard(legacytest.Row{
			ComponentName: "example.org/app", ArtefactKind: "resource", ArtefactName: "image", ArtefactType: "ociImage",
			ExtraID: map[string]string{"os": "linux"},
		}, 30, rescoringOf(openssl("CVE-2024-0001"), "finding/vulnerability", "MEDIUM", "artefact")),
		dashboard(legacytest.Row{
			ComponentName: "example.org/app", ArtefactKind: "resource", ArtefactName: "image", ArtefactVersion: "1.2.0",
			ArtefactType: "ociImage",
		}, 7, rescoringOf(openssl("CVE-2024-0003"), "finding/vulnerability", "LOW", "single")),
		dashboard(legacytest.Row{}, 8, rescoringOf(malware("bin/y", nil)["finding"].(map[string]any), "finding/malware", "NONE", "malware")),
		// The same decision a second time, and one that decides nothing.
		dashboard(legacytest.Row{ID: strings.Repeat("f", 32)}, 5, func() map[string]any {
			again := rescoringOf(openssl("CVE-2024-0001"), "finding/vulnerability", "NONE", "global")
			again["matching_rules"] = []any{"another-rule"}
			return again
		}()),
		dashboard(legacytest.Row{}, 9, map[string]any{"finding": openssl("CVE-2024-0001"), "referenced_type": "finding/vulnerability", "user": map[string]any{}}),
	)
	// Apart from the scan information, of which a later test wants to know the times.
	apt := 14 * day
	legacy.Insert(t, dashboard(legacytest.Row{ComponentName: "example.org/other"}, 4, func() map[string]any {
		timed := rescoringOf(openssl("CVE-2024-0001"), "finding/vulnerability", "LOW", "timed")
		timed["allowed_processing_time"] = fmt.Sprintf("%ds", int(apt.Seconds()))
		timed["due_date"] = at(-30).Format(time.DateOnly)
		return timed
	}()))

	wantTypes := map[string]*importer.TypeCount{
		"finding/vulnerability": {Rows: 5, Imported: 3, Skipped: map[string]int64{
			legacymodel.ReasonFinding: 1, legacymodel.ReasonUnknownKind: 1,
		}},
		"finding/malware":         {Rows: 3, Imported: 2, Skipped: map[string]int64{legacymodel.ReasonNotCategorisable: 1}},
		"compliance/snapshots":    {Rows: 1, Skipped: map[string]int64{importer.ReasonNotImported: 1}},
		"meta/artefact_scan_info": {Rows: 1, Imported: 1},
		"meta/responsibles":       {Rows: 1, Imported: 1},
		"structure_info":          {Rows: 1, Skipped: map[string]int64{legacymodel.ReasonNUL: 1}},
		"rescorings": {Rows: 8, Imported: 6, Skipped: map[string]int64{
			importer.ReasonDuplicate: 1, legacymodel.ReasonNoSeverity: 1,
		}},
	}

	empty := snapshot(t, db)
	t.Run("a dry run counts what an import would and writes nothing", func(t *testing.T) {
		report, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.DryRun = true })
		require.NoError(t, err)
		require.True(t, report.DryRun)
		require.Zero(t, report.Operation)
		require.Equal(t, wantTypes, report.Types)
		require.Equal(t, empty, snapshot(t, db))
	})

	var progress []importer.Progress
	report, err := run(t, t.Context(), db, legacy, func(o *importer.Options) {
		o.BatchSize = 3
		o.Progress = func(p importer.Progress) { progress = append(progress, p) }
	})
	require.NoError(t, err)

	t.Run("the report counts every row by type and says why rows were left out", func(t *testing.T) {
		require.False(t, report.DryRun || report.AlreadyImported || report.Resumed)
		require.Equal(t, wantTypes, report.Types)
		require.EqualValues(t, 5, report.FindingsOpened)
		require.Zero(t, report.FindingsChanged)
		require.EqualValues(t, 5, report.Assessed)
		require.EqualValues(t, 5, report.AssessmentsChanged)
		require.Zero(t, report.Unassessed)
		require.EqualValues(t, 5, report.LegacyStates)
		require.EqualValues(t, 4, report.LegacyRescored)
		var phases []string
		for _, phase := range report.Phases {
			phases = append(phases, phase.Phase)
		}
		require.Equal(t, []string{importer.PhaseRows, importer.PhaseReassess, importer.PhaseLegacyEffective}, phases)
	})

	t.Run("the operation ends succeeded, with everything processed", func(t *testing.T) {
		op := operation(t, db)
		require.Equal(t, report.Operation, op.ID)
		require.Equal(t, store.OperationSucceeded, op.State)
		require.NotNil(t, op.Total)
		require.Equal(t, *op.Total, op.Processed)
		// 20 rows, 5 pairs, and the 8 rows that are findings once more.
		require.EqualValues(t, 20+5+8, op.Processed)
		require.Empty(t, op.LeaseOwner)
		require.JSONEq(t, `"done"`, string(storetest.Value[[]byte](t, db, `SELECT cursor->'phase' FROM operations WHERE id = $1`, op.ID)))

		require.NotEmpty(t, progress)
		last := progress[len(progress)-1]
		require.Equal(t, op.Processed, last.Processed)
		require.Equal(t, *op.Total, last.Total)
		for i := 1; i < len(progress); i++ {
			require.GreaterOrEqual(t, progress[i].Processed, progress[i-1].Processed)
			require.LessOrEqual(t, progress[i].Processed, progress[i].Total)
		}
	})

	t.Run("usages are imported with their kind, and a row without component version is a usage of its own", func(t *testing.T) {
		type usage struct {
			Component, Version, Kind, Name, Type, Extra, Origin string
			Linked                                              bool
		}
		rows, err := db.Pool.Query(t.Context(), `
			SELECT r.component_name, r.component_version, r.kind, r.name, r.type, r.extra_identity_key, r.origin, a.digest LIKE 'upload:%'
			FROM resources r JOIN artifacts a ON a.id = r.artifact_id ORDER BY r.kind, r.name, r.component_version`)
		require.NoError(t, err)
		var usages []usage
		for rows.Next() {
			var u usage
			require.NoError(t, rows.Scan(&u.Component, &u.Version, &u.Kind, &u.Name, &u.Type, &u.Extra, &u.Origin, &u.Linked))
			usages = append(usages, u)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []usage{
			{"example.org/app", "", "resource", "image", "ociImage", "", "import", true},
			{"example.org/app", "1.2.0", "resource", "image", "ociImage", "os:linux", "import", true},
			{"", "", "runtime", "cluster-a", "runtime", "", "import", true},
			{"example.org/app", "1.2.0", "source", "sources", "git", "", "import", true},
		}, usages)
	})

	// finding returns one column of the finding with the given id of its issue.
	findingOf := func(issue string) int64 {
		return count(t, db, `SELECT id FROM findings WHERE key LIKE '%' || $1`, issue)
	}

	t.Run("a finding keeps its data with the severity, its datasource and the times of its row", func(t *testing.T) {
		id := findingOf("CVE-2024-0001")
		finding, err := db.Store.GetFinding(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, scan.FindingTypeVulnerability, finding.Type)
		require.Equal(t, "bdba", finding.Datasource)
		require.Equal(t, "openssl|1.1.1|CVE-2024-0001", finding.Key)
		want, err := json.Marshal(vulnerability("CVE-2024-0001", 7.5, "HIGH"), ocmruntime.JSONOptions)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(finding.Data))
		require.True(t, at(100).Equal(finding.FirstSeenAt), "first seen %s", finding.FirstSeenAt)
		require.True(t, at(10).Equal(finding.LastSeenAt), "last seen %s", finding.LastSeenAt)
		require.Nil(t, finding.ResolvedAt)

		require.True(t, at(120).Truncate(day).Equal(storetest.Value[time.Time](t, db,
			`SELECT first_discovered_at::timestamptz FROM finding_lineage WHERE subject = 'openssl|CVE-2024-0001'`)),
			"the discovery date of the row is the first discovery")
		require.True(t, at(90).Truncate(day).Equal(storetest.Value[time.Time](t, db,
			`SELECT first_discovered_at::timestamptz FROM finding_lineage WHERE subject = 'openssl|CVE-2024-0002'`)),
			"without one it is the day the row was created")
	})

	t.Run("scan information is a succeeded scan at the time of the row, in the partition of its month", func(t *testing.T) {
		scans, _, err := db.Store.ListScans(t.Context(), store.ScanFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, scans, 1)
		require.Equal(t, store.ScanKindUpload, scans[0].Kind)
		require.Equal(t, store.ScanSucceeded, scans[0].Status)
		require.Equal(t, "bdba", scans[0].Scanner)
		require.True(t, at(10).Equal(scans[0].FinishedAt))
		require.JSONEq(t, `{"report_url": "https://bdba.example.org/products/1"}`, string(scans[0].Details))
		require.Zero(t, count(t, db, `SELECT count(*) FROM scans_default`))
		require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM artifact_scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE r.name = 'image' AND r.component_version = '1.2.0' AND s.scanner = 'bdba' AND s.last_status = 'succeeded'`))
	})

	t.Run("an entry the service has no table for is kept as it is", func(t *testing.T) {
		entries, _, err := db.Store.ListLegacyMetadata(t.Context(), store.LegacyMetadataFilter{}, store.Page{})
		require.NoError(t, err)
		require.Len(t, entries, 1)
		entry := entries[0]
		require.Len(t, entry.ID, 64)
		require.Equal(t, "meta/responsibles", entry.Type)
		require.Equal(t, "responsibles", entry.Datasource)
		require.Equal(t, "finding/vulnerability", entry.ReferencedType)
		require.Equal(t, []string{"example.org/app", "1.2.0", "resource", "image", "1.2.0", "ociImage", "os:linux"},
			[]string{entry.ComponentName, entry.ComponentVersion, entry.ArtefactKind, entry.ArtefactName, entry.ArtefactVersion, entry.ArtefactType, entry.ExtraIdentityKey})
		require.JSONEq(t, `{"referenced_type": "finding/vulnerability", "responsibles": [{"identifiers": []}]}`, string(entry.Data))
		require.JSONEq(t, `{"component_name": "example.org/app", "component_version": "1.2.0", "artefact_kind": "resource", "artefact":
			{"artefact_name": "image", "artefact_version": "1.2.0", "artefact_type": "ociImage", "artefact_extra_id": {"os": "linux"}}}`, string(entry.Artefact))
		var meta map[string]any
		require.NoError(t, json.Unmarshal(entry.Meta, &meta))
		require.Equal(t, "meta/responsibles", meta["type"])
	})

	t.Run("rescorings keep their scope, author and instant, and belong to no tenant", func(t *testing.T) {
		rescorings, _, err := db.Store.ListRescorings(t.Context(), store.RescoringFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, rescorings, 6)
		byUser := map[string]store.Rescoring{}
		for _, rescoring := range rescorings {
			var author struct {
				Username string `json:"username"`
			}
			require.NoError(t, json.Unmarshal(rescoring.Author, &author))
			byUser[author.Username] = rescoring
			require.Empty(t, rescoring.Tenant)
			require.Empty(t, rescoring.AuthorID)
			require.Equal(t, "decided by "+author.Username, rescoring.Comment)
			require.Equal(t, []string{"custom-rescoring"}, rescoring.MatchingRules)
		}
		require.Equal(t, triage.RescoringScope{Scope: triage.ScopeGlobal}, byUser["global"].Scope)
		require.True(t, at(5).Equal(byUser["global"].CreatedAt))
		require.Equal(t, triage.RescoringScope{Scope: triage.ScopeComponent, ComponentName: "example.org/app"}, byUser["component"].Scope)
		require.Equal(t, triage.RescoringScope{
			Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "image", ExtraIdentityKey: "os:linux", Kind: scan.KindResource,
		}, byUser["artefact"].Scope)
		require.Equal(t, map[string]string{"os": "linux"}, byUser["artefact"].ExtraIdentity)
		require.True(t, at(30).Equal(byUser["artefact"].CreatedAt))
		require.Equal(t, triage.RescoringScope{
			Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "image", ResourceVersion: "1.2.0", Kind: scan.KindResource,
		}, byUser["single"].Scope)
		require.Nil(t, byUser["single"].ExtraIdentity)
		require.Equal(t, triage.FindingTypeMalware, byUser["malware"].FindingType)
		require.Equal(t, triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-0001"}}, byUser["global"].Subject)

		require.NotNil(t, byUser["timed"].AllowedProcessingTime)
		require.Equal(t, apt, *byUser["timed"].AllowedProcessingTime)
		require.NotNil(t, byUser["timed"].DueDate)
		require.Equal(t, at(-30).Format(time.DateOnly), byUser["timed"].DueDate.Format(time.DateOnly))
		require.Nil(t, byUser["global"].AllowedProcessingTime)
	})

	// effective returns the effective severity of the finding with the given issue.
	assessments, _, err := db.Store.ListAssessments(t.Context(), store.AssessmentFilter{Visible: store.AllTenants()}, store.Page{Size: 100})
	require.NoError(t, err)
	byKey := map[string]store.Assessment{}
	for _, assessment := range assessments {
		byKey[assessment.Finding.Key] = assessment
	}

	t.Run("every finding is assessed in its usage: the most specific rescoring decides", func(t *testing.T) {
		require.Len(t, assessments, 5)
		first := byKey["openssl|1.1.1|CVE-2024-0001"]
		require.Equal(t, "HIGH", first.Severity)
		require.Equal(t, "MEDIUM", first.EffectiveSeverity, "the rescoring for the artefact, not the newer one for everything")
		require.Equal(t, at(120).Format(time.DateOnly), first.DiscoveredAt.Format(time.DateOnly))
		require.NotNil(t, first.DueDate)
		require.Equal(t, at(120).Add(90*day).Format(time.DateOnly), first.DueDate.Format(time.DateOnly))

		require.Equal(t, "MEDIUM", byKey["openssl|1.1.1|CVE-2024-0002"].EffectiveSeverity, "by the rescoring for the component")
		require.Equal(t, "CRITICAL", byKey["openssl|1.1.1|CVE-2024-0002"].Severity)
		require.Equal(t, "LOW", byKey["openssl|1.1.1|CVE-2024-0003"].EffectiveSeverity, "by the rescoring for the one usage")
		require.Empty(t, byKey["openssl|1.1.1|CVE-2024-0003"].Resource.ComponentVersion)

		source := byKey["sha256:aa|src/x.bin|Eicar-Test"]
		require.Equal(t, scan.KindSource, source.Resource.Kind)
		require.Equal(t, "BLOCKER", source.EffectiveSeverity, "categorised by the severity of its data")
		require.Equal(t, 16, source.EffectiveValue)
		require.NotNil(t, source.DueDate)
		require.Equal(t, at(70).Add(7*day).Format(time.DateOnly), source.DueDate.Format(time.DateOnly))

		running := byKey["sha256:aa|bin/y|Eicar-Test"]
		require.Equal(t, scan.KindRuntime, running.Resource.Kind)
		require.Equal(t, "NONE", running.EffectiveSeverity)
		require.Nil(t, running.DueDate)

		require.EqualValues(t, 5, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'upload'`),
			"the first assessment of each is the one that holds")
		require.Zero(t, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' <> 'upload'`))
	})

	// legacy returns the legacy effective state that was recorded for a finding.
	legacyOf := func(key string) importer.LegacyEffective {
		assessment := byKey[key]
		events, _, err := db.Store.ListEvents(t.Context(), store.EventFilter{
			Visible: store.AllTenants(), Kinds: []string{store.EventImportLegacyEffective}, FindingID: assessment.Finding.ID,
		}, store.Page{})
		require.NoError(t, err)
		require.Len(t, events, 1, key)
		require.NotNil(t, events[0].ResourceID)
		require.Equal(t, assessment.ResourceID, *events[0].ResourceID)
		require.NotNil(t, events[0].ArtifactID)
		require.Equal(t, assessment.Finding.ArtifactID, *events[0].ArtifactID)
		require.Equal(t, store.ActorSystem, events[0].Actor)
		var state importer.LegacyEffective
		require.NoError(t, json.Unmarshal(events[0].Data, &state))
		return state
	}

	t.Run("the effective state each finding had in odg-core is recorded: there the newest rescoring decided", func(t *testing.T) {
		require.EqualValues(t, 5, count(t, db, `SELECT count(*) FROM events WHERE kind = 'import.legacy_effective'`))
		active, err := db.Store.ActiveTriagePolicy(t.Context())
		require.NoError(t, err)

		first := legacyOf("openssl|1.1.1|CVE-2024-0001")
		require.Equal(t, "HIGH", first.Severity)
		require.Equal(t, "NONE", first.EffectiveSeverity, "the newer rescoring, though it is for everything")
		require.NotNil(t, first.Rescoring)
		require.Equal(t, "NONE", first.Rescoring.Severity)
		require.Equal(t, triage.ScopeGlobal, first.Rescoring.Scope)
		require.True(t, at(5).Equal(first.Rescoring.CreationDate))
		require.Len(t, first.Rescoring.LegacyID, 32)
		require.Nil(t, first.DueDate)
		require.Equal(t, at(120).Format(time.DateOnly), first.DiscoveryDate)
		require.Equal(t, "2592000s", first.AllowedProcessingTime)
		require.Equal(t, active.Hash, first.TriagePolicy)

		second := legacyOf("openssl|1.1.1|CVE-2024-0002")
		require.Equal(t, "MEDIUM", second.EffectiveSeverity)
		require.Equal(t, triage.ScopeComponent, second.Rescoring.Scope)
		require.NotNil(t, second.DueDate)
		require.Equal(t, at(90).Add(90*day).Format(time.DateOnly), *second.DueDate)

		source := legacyOf("sha256:aa|src/x.bin|Eicar-Test")
		require.Equal(t, "BLOCKER", source.EffectiveSeverity)
		require.Nil(t, source.Rescoring)
		require.NotNil(t, source.DueDate)
		require.Equal(t, at(70).Add(7*day).Format(time.DateOnly), *source.DueDate)

		require.Equal(t, "NONE", legacyOf("sha256:aa|bin/y|Eicar-Test").EffectiveSeverity)
		require.Equal(t, "LOW", legacyOf("openssl|1.1.1|CVE-2024-0003").EffectiveSeverity)
	})

	imported := snapshot(t, db)
	t.Run("nothing went into a default partition, and nothing was queued", func(t *testing.T) {
		require.Zero(t, imported["scans_default"])
		require.Zero(t, imported["events_default"])
		require.Zero(t, imported["scan_tasks"])
		require.EqualValues(t, 4, imported["resources"])
		require.EqualValues(t, 5, imported["findings"])
		require.EqualValues(t, 6, imported["rescorings"])
		// The months from the oldest row to this one have partitions of their own.
		for _, table := range []string{"scans", "events"} {
			name := table + "_" + at(100).Format("200601")
			require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM pg_class WHERE relname = $1`, name), name)
		}
	})

	t.Run("a source that was imported is not imported again", func(t *testing.T) {
		again, err := run(t, t.Context(), db, legacy, nil)
		require.NoError(t, err)
		require.True(t, again.AlreadyImported)
		require.Equal(t, report.Operation, again.Operation)
		require.Equal(t, report.Counts, again.Counts, "it reports what the import did")
		require.Equal(t, imported, snapshot(t, db))
	})

	// What is counted when every row is there already.
	wantAgain := maps.Clone(wantTypes)
	wantAgain["rescorings"] = &importer.TypeCount{Rows: 8, Skipped: map[string]int64{importer.ReasonDuplicate: 7, legacymodel.ReasonNoSeverity: 1}}
	wantAgain["meta/artefact_scan_info"] = &importer.TypeCount{Rows: 1, Skipped: map[string]int64{importer.ReasonAlreadyRecorded: 1}}

	t.Run("a dry run after the import finds the rescorings and the scan there", func(t *testing.T) {
		dry, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.DryRun = true })
		require.NoError(t, err)
		require.Equal(t, wantAgain, dry.Types)
		require.Equal(t, imported, snapshot(t, db))
	})

	t.Run("forced, every row is gone over again and what is there is left as it is", func(t *testing.T) {
		// What a finding, a rescoring and an assessment are, and when they were written.
		const written = `SELECT
			(SELECT string_agg(id::text || first_seen_at::text || last_seen_at::text || data::text, ',' ORDER BY id) FROM findings) ||
			(SELECT string_agg(id::text || created_at::text || severity, ',' ORDER BY id) FROM rescorings) ||
			(SELECT string_agg(finding_id::text || resource_id::text || effective_severity || updated_at::text, ',' ORDER BY finding_id, resource_id) FROM assessments) ||
			(SELECT string_agg(id::text || finished_at::text, ',' ORDER BY id) FROM scans)`
		before := storetest.Value[string](t, db, written)
		forced, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.Force = true })
		require.NoError(t, err)
		require.False(t, forced.AlreadyImported)
		require.NotEqual(t, report.Operation, forced.Operation)
		require.Equal(t, wantAgain, forced.Types)
		require.Zero(t, forced.FindingsOpened)
		require.Zero(t, forced.FindingsChanged)
		require.Zero(t, forced.AssessmentsChanged)
		require.EqualValues(t, 5, forced.LegacyStates)

		after := snapshot(t, db)
		for _, table := range tables {
			switch table {
			case "operations":
				require.Equal(t, imported[table]+1, after[table])
			case "events":
				// The operation, and the legacy effective states as of this import.
				require.Equal(t, imported[table]+2+5, after[table])
			default:
				require.Equal(t, imported[table], after[table], table)
			}
		}
		require.Equal(t, before, storetest.Value[string](t, db, written))
	})
}

// Test_Integration_ImportIntoWhatIsThere imports rows about a usage the service knows
// from a scan policy: the findings belong to the artifact the usage is.
func Test_Integration_ImportIntoWhatIsThere(t *testing.T) {
	db, legacy := newTarget(t), legacytest.New(t)
	ctx := t.Context()
	now := db.Now(t).Truncate(time.Second)

	resource := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "image", Version: "1.2.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"os": "linux"}, Digest: "sha256:" + strings.Repeat("ab", 32),
	}
	known, err := db.Store.UpsertResource(ctx, "", resource, store.OriginPolicy, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, known.ArtifactID)
	// A second usage of the same content.
	other := resource
	other.ComponentVersion, other.Version = "1.3.0", "1.3.0"
	_, err = db.Store.UpsertResource(ctx, "", other, store.OriginPolicy, nil, nil)
	require.NoError(t, err)

	legacy.Insert(t,
		image(legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0001", 7.5, "HIGH"),
			CreatedAt: now.Add(-50 * day), UpdatedAt: now.Add(-20 * day),
		}),
		// The same finding, for the usage that is the same artifact: one finding to the service.
		func() legacytest.Row {
			row := image(legacytest.Row{
				Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0001", 7.5, "HIGH"),
				CreatedAt: now.Add(-40 * day), UpdatedAt: now.Add(-10 * day), DiscoveryDate: now.Add(-60 * day).Truncate(day),
			})
			row.ComponentVersion, row.ArtefactVersion = "1.3.0", "1.3.0"
			return row
		}(),
		image(legacytest.Row{Type: "meta/artefact_scan_info", Datasource: "bdba", CreatedAt: now.Add(-50 * day), UpdatedAt: now.Add(-20 * day)}),
		// Older scan information for the same artifact and scanner.
		func() legacytest.Row {
			row := image(legacytest.Row{Type: "meta/artefact_scan_info", Datasource: "bdba", CreatedAt: now.Add(-50 * day), UpdatedAt: now.Add(-30 * day)})
			row.ComponentVersion, row.ArtefactVersion = "1.3.0", "1.3.0"
			return row
		}(),
	)

	report, err := run(t, ctx, db, legacy, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]*importer.TypeCount{
		"finding/vulnerability": {Rows: 2, Imported: 2},
		// Which of the two is the older one depends on the order of their keys: it is
		// either left out, or recorded before the newer one.
		"meta/artefact_scan_info": report.Types["meta/artefact_scan_info"],
	}, report.Types)
	require.EqualValues(t, 1, report.FindingsOpened)

	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM resources`), "no usage was added")
	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM resources WHERE origin = 'policy'`), "and they stay what a policy selected")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM artifacts`), "nor an artifact")
	finding, err := db.Store.FindFinding(ctx, *known.ArtifactID, "bdba", scan.FindingTypeVulnerability, "openssl|1.1.1|CVE-2024-0001")
	require.NoError(t, err)
	require.True(t, now.Add(-50*day).Equal(finding.FirstSeenAt), "seen first when the first of the rows was")
	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM assessments WHERE finding_id = $1`, finding.ID), "assessed in both usages")
	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'import.legacy_effective' AND finding_id = $1`, finding.ID),
		"and its legacy state is recorded for both")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM finding_lineage`), "the usages are one lineage")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM finding_lineage WHERE first_discovered_at = $1::date`,
		now.Add(-60*day).Format(time.DateOnly)), "discovered when the first of the rows says")

	state, err := db.Store.ArtifactScans(ctx, []int64{*known.ArtifactID})
	require.NoError(t, err)
	require.Len(t, state, 1)
	require.True(t, now.Add(-20*day).Equal(state[0].FinishedAt), "the newer scan information is the scan state")
	scans := report.Types["meta/artefact_scan_info"]
	require.EqualValues(t, 2, scans.Rows)
	require.Equal(t, scans.Imported, count(t, db, `SELECT count(*) FROM scans`))
	require.EqualValues(t, 2, scans.Imported+scans.Skipped[importer.ReasonAlreadyRecorded])
}

// synthetic fills a legacy database with n rows and returns what they are.
func synthetic(tb testing.TB, db *storetest.DB, legacy *legacytest.DB, n int) legacytest.Mix {
	tb.Helper()
	rows, mix := legacytest.Synthetic(n, db.Now(tb).Truncate(time.Second).Add(-400*day))
	legacy.Insert(tb, rows...)
	return mix
}

// requireImported checks that every synthetic row is in the service exactly once.
func requireImported(t *testing.T, db *storetest.DB, mix legacytest.Mix, report *importer.Report) {
	t.Helper()
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM findings`))
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM (SELECT DISTINCT artifact_id, type, datasource, key FROM findings) f`))
	require.EqualValues(t, mix.Usages+mix.ScanInfos, count(t, db, `SELECT count(*) FROM resources`))
	require.EqualValues(t, mix.Rescorings, count(t, db, `SELECT count(*) FROM rescorings`))
	require.EqualValues(t, mix.Rescorings, count(t, db, `SELECT count(*) FROM events WHERE kind = 'rescoring.created'`))
	require.EqualValues(t, mix.ScanInfos, count(t, db, `SELECT count(*) FROM scans`))
	require.Zero(t, count(t, db, `SELECT count(*) FROM scans_default`))
	require.Zero(t, count(t, db, `SELECT count(*) FROM events_default`))
	require.EqualValues(t, mix.Kept, count(t, db, `SELECT count(*) FROM legacy_metadata`))
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM assessments`))
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.opened'`))
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`),
		"each finding was assessed once")
	require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM events WHERE kind = 'import.legacy_effective'`))
	require.EqualValues(t, mix.Findings, count(t, db,
		`SELECT count(*) FROM (SELECT DISTINCT resource_id, finding_id FROM events WHERE kind = 'import.legacy_effective') e`),
		"and its legacy state recorded once")

	require.Equal(t, map[string]*importer.TypeCount{
		"finding/vulnerability":   {Rows: int64(mix.Findings), Imported: int64(mix.Findings)},
		"rescorings":              {Rows: int64(mix.Rescorings), Imported: int64(mix.Rescorings)},
		"meta/artefact_scan_info": {Rows: int64(mix.ScanInfos), Imported: int64(mix.ScanInfos)},
		"structure_info":          {Rows: int64(mix.Kept), Imported: int64(mix.Kept)},
		"compliance/snapshots":    {Rows: int64(mix.Snapshots), Skipped: map[string]int64{importer.ReasonNotImported: int64(mix.Snapshots)}},
	}, report.Types)
	require.EqualValues(t, mix.Findings, report.FindingsOpened)
	require.EqualValues(t, mix.Findings, report.Assessed)
	require.EqualValues(t, mix.Findings, report.AssessmentsChanged)
	require.EqualValues(t, mix.Findings, report.LegacyStates)

	op := operation(t, db)
	require.Equal(t, store.OperationSucceeded, op.State)
	require.NotNil(t, op.Total)
	require.Equal(t, *op.Total, op.Processed)
	rows := mix.Findings + mix.Rescorings + mix.ScanInfos + mix.Kept + mix.Snapshots
	require.EqualValues(t, rows+2*mix.Findings, op.Processed, "every row, every finding in its usage, and every finding once more")
}

// Test_Integration_ImportIsResumed kills an import in each of its phases, right after a
// batch was committed, and runs it again: in the end every row is imported exactly once.
func Test_Integration_ImportIsResumed(t *testing.T) {
	db, legacy := newTarget(t), legacytest.New(t)
	const rows, batch = 10_000, 500
	mix := synthetic(t, db, legacy, rows)

	// killAfter runs the import until the given number of batches of a phase were
	// committed, and then takes the process away.
	killAfter := func(phase string, batches int) (seen int) {
		ctx, kill := context.WithCancel(t.Context())
		defer kill()
		_, err := run(t, ctx, db, legacy, func(o *importer.Options) {
			o.BatchSize = batch
			o.Progress = func(p importer.Progress) {
				if p.Phase != phase {
					return
				}
				if seen++; seen == batches {
					kill()
				}
			}
		})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "it continues there when it is run again")
		return seen
	}
	position := func() (phase string, processed int64) {
		op := operation(t, db)
		require.Equal(t, store.OperationRunning, op.State)
		var cursor struct {
			Phase string `json:"phase"`
		}
		require.NoError(t, json.Unmarshal(op.Cursor, &cursor))
		return cursor.Phase, op.Processed
	}

	require.Equal(t, 3, killAfter(importer.PhaseRows, 3))
	phase, processed := position()
	require.Equal(t, importer.PhaseRows, phase)
	require.Positive(t, processed)
	require.Less(t, processed, int64(rows))
	first := operation(t, db).ID

	require.Equal(t, 2, killAfter(importer.PhaseReassess, 2))
	phase, processed = position()
	require.Equal(t, importer.PhaseReassess, phase)
	require.EqualValues(t, rows+2*batch, processed)
	require.EqualValues(t, 2*batch, count(t, db, `SELECT count(*) FROM assessments`), "two batches are assessed, the rest is not yet")

	require.Equal(t, 4, killAfter(importer.PhaseLegacyEffective, 4))
	phase, processed = position()
	require.Equal(t, importer.PhaseLegacyEffective, phase)
	require.EqualValues(t, rows+mix.Findings+4*batch, processed)
	require.EqualValues(t, 4*batch, count(t, db, `SELECT count(*) FROM events WHERE kind = 'import.legacy_effective'`))

	report, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize = batch })
	require.NoError(t, err)
	require.True(t, report.Resumed)
	require.Equal(t, first, report.Operation, "it is one import from the first run to the last")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM operations WHERE kind = 'legacy_import'`))
	requireImported(t, db, mix, report)
	require.Len(t, report.Phases, 1, "the last run only did what was left")
	require.Equal(t, importer.PhaseLegacyEffective, report.Phases[0].Phase)
}

// Test_Integration_ImportLease is about who runs an import: one process at a time, and
// another one after the first is gone.
func Test_Integration_ImportLease(t *testing.T) {
	db, legacy := newTarget(t), legacytest.New(t)
	mix := synthetic(t, db, legacy, 400)
	const batch = 50

	t.Run("while a process runs the import, a second one is refused", func(t *testing.T) {
		committed, proceed := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-proceed:
			default:
				close(proceed)
			}
		})
		type outcome struct {
			report *importer.Report
			err    error
		}
		done := make(chan outcome, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			first := true
			report, err := run(t, ctx, db, legacy, func(o *importer.Options) {
				o.BatchSize = batch
				o.Progress = func(importer.Progress) {
					if first {
						first = false
						close(committed)
						select {
						case <-proceed:
						case <-ctx.Done():
						}
					}
				}
			})
			done <- outcome{report, err}
		}()
		select {
		case <-committed:
		case result := <-done:
			require.FailNow(t, "the first run ended before its first batch", "%v", result.err)
		case <-time.After(wait):
			require.FailNow(t, "the first run committed nothing")
		}

		_, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize = batch })
		require.ErrorIs(t, err, importer.ErrRunning)
		_, err = run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize, o.Force = batch, true })
		require.ErrorIs(t, err, importer.ErrRunning, "forcing does not take an import from a process that runs it")

		close(proceed)
		select {
		case result := <-done:
			require.NoError(t, result.err)
			requireImported(t, db, mix, result.report)
		case <-time.After(wait):
			require.FailNow(t, "the first run did not end")
		}
	})

	t.Run("a process that dies keeps its lease, and when that has run out the next run continues", func(t *testing.T) {
		db, legacy := newTarget(t), legacytest.New(t)
		mix := synthetic(t, db, legacy, 400)
		died := errors.New("the process died")
		die := func() (err error) {
			// Between the commit of a batch and anything the process could do after it.
			defer func() {
				if recovered := recover(); recovered != nil {
					err, _ = recovered.(error)
				}
			}()
			batches := 0
			_, err = run(t, t.Context(), db, legacy, func(o *importer.Options) {
				o.BatchSize = batch
				o.Progress = func(importer.Progress) {
					if batches++; batches == 3 {
						panic(died)
					}
				}
			})
			return err
		}
		require.ErrorIs(t, die(), died)
		op := operation(t, db)
		require.Equal(t, store.OperationRunning, op.State)
		require.NotEmpty(t, op.LeaseOwner)
		processed := op.Processed
		require.Positive(t, processed)

		_, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize = batch })
		require.ErrorIs(t, err, importer.ErrRunning, "its lease has not run out")
		require.Equal(t, processed, operation(t, db).Processed)

		expire(t, db)
		report, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize = batch })
		require.NoError(t, err)
		require.True(t, report.Resumed)
		require.Equal(t, op.ID, report.Operation)
		requireImported(t, db, mix, report)
	})

	t.Run("an import that was begun is started over when that is forced", func(t *testing.T) {
		db, legacy := newTarget(t), legacytest.New(t)
		mix := synthetic(t, db, legacy, 400)
		ctx, kill := context.WithCancel(t.Context())
		defer kill()
		_, err := run(t, ctx, db, legacy, func(o *importer.Options) {
			o.BatchSize = batch
			o.Progress = func(p importer.Progress) {
				if p.Phase == importer.PhaseReassess {
					kill()
				}
			}
		})
		require.ErrorIs(t, err, context.Canceled)
		begun := operation(t, db)

		report, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize, o.Force = batch, true })
		require.NoError(t, err)
		require.NotEqual(t, begun.ID, report.Operation)
		require.False(t, report.Resumed)
		given, err := db.Store.GetOperation(t.Context(), begun.ID)
		require.NoError(t, err)
		require.Equal(t, store.OperationFailed, given.State)
		require.Contains(t, given.Error, "--force")

		// Everything is there once; the rows the first run imported were found there.
		require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM findings`))
		require.EqualValues(t, mix.Rescorings, count(t, db, `SELECT count(*) FROM rescorings`))
		require.EqualValues(t, mix.ScanInfos, count(t, db, `SELECT count(*) FROM scans`))
		require.EqualValues(t, mix.Kept, count(t, db, `SELECT count(*) FROM legacy_metadata`))
		require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM assessments`))
		require.EqualValues(t, mix.Findings, count(t, db, `SELECT count(*) FROM events WHERE kind = 'import.legacy_effective'`))
		require.Equal(t, &importer.TypeCount{Rows: int64(mix.Rescorings), Skipped: map[string]int64{importer.ReasonDuplicate: int64(mix.Rescorings)}},
			report.Types["rescorings"])
		require.Zero(t, report.FindingsOpened)
	})

	t.Run("the import of another source does not wait for one that was begun and not finished", func(t *testing.T) {
		db, legacy, second := newTarget(t), legacytest.New(t), legacytest.New(t)
		synthetic(t, db, legacy, 200)
		other := synthetic(t, db, second, 100)
		ctx, kill := context.WithCancel(t.Context())
		defer kill()
		_, err := run(t, ctx, db, legacy, func(o *importer.Options) {
			o.BatchSize = batch
			o.Progress = func(importer.Progress) { kill() }
		})
		require.ErrorIs(t, err, context.Canceled)
		begun := operation(t, db)

		report, err := run(t, t.Context(), db, second, nil)
		require.NoError(t, err, "the import of the other source runs beside the unfinished one")
		require.NotEqual(t, begun.ID, report.Operation)
		require.EqualValues(t, other.Rescorings, report.Types["rescorings"].Rows)
		left, err := db.Store.GetOperation(t.Context(), begun.ID)
		require.NoError(t, err)
		require.Equal(t, store.OperationRunning, left.State, "and leaves it to its source")

		// A process that holds the import of one source keeps none out of another.
		db.Exec(t, `UPDATE operations SET lease_owner = 'test/held', lease_expires_at = now() + interval '1 hour' WHERE id = $1`, begun.ID)
		_, err = run(t, t.Context(), db, legacy, nil)
		require.ErrorIs(t, err, importer.ErrRunning)
		_, err = run(t, t.Context(), db, second, func(o *importer.Options) { o.Force = true })
		require.NoError(t, err)

		expire(t, db)
		continued, err := run(t, t.Context(), db, legacy, func(o *importer.Options) { o.BatchSize = batch })
		require.NoError(t, err)
		require.Equal(t, begun.ID, continued.Operation, "the unfinished one was not taken from its source")
		require.True(t, continued.Resumed)
		require.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM operations WHERE kind = 'legacy_import' AND state = 'succeeded'`))
	})
}

// Test_Integration_ImportTenants pins what an import means to tenants: what is imported
// belongs to no tenant. A rescoring of no tenant applies to the usage a tenant's scan
// policy creates later for the same resource; that usage is the tenant's own, and the
// imported usage keeps its artifact and its assessments beside it.
func Test_Integration_ImportTenants(t *testing.T) {
	db, legacy := newTarget(t), legacytest.New(t)
	ctx := t.Context()
	now := db.Now(t).Truncate(time.Second)
	openssl := map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"}

	legacy.Insert(t,
		image(legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", Data: vulnerability("CVE-2024-0001", 7.5, "HIGH"),
			CreatedAt: now.Add(-50 * day), UpdatedAt: now.Add(-20 * day),
		}),
		legacytest.Row{
			Type: "rescorings", Datasource: "delivery-dashboard", CreatedAt: now.Add(-10 * day),
			ComponentName: "example.org/app", ArtefactKind: "resource", ArtefactName: "image", ArtefactType: "ociImage",
			ExtraID: map[string]string{"os": "linux"},
			Data:    rescoringOf(openssl, "finding/vulnerability", "MEDIUM", "artefact"),
		},
	)
	_, err := run(t, ctx, db, legacy, nil)
	require.NoError(t, err)

	require.Empty(t, storetest.Value[string](t, db, `SELECT tenant FROM resources`), "the imported usage belongs to no tenant")
	require.Empty(t, storetest.Value[string](t, db, `SELECT tenant FROM rescorings`), "nor does the imported rescoring")
	imported := storetest.Value[int64](t, db, `SELECT id FROM resources`)
	importedArtifact := storetest.Value[int64](t, db, `SELECT artifact_id FROM resources WHERE id = $1`, imported)
	rescoring := storetest.Value[string](t, db, `SELECT id::text FROM rescorings`)
	effective := func(resource int64) string {
		return storetest.Value[string](t, db,
			`SELECT effective_severity || '/' || COALESCE(rescoring_id::text, '') FROM assessments WHERE resource_id = $1`, resource)
	}
	require.Equal(t, "MEDIUM/"+rescoring, effective(imported))

	// A scan policy of a tenant selects the same resource, and a scanner finds the same
	// vulnerability in its content.
	resource := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "image", Version: "1.2.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"os": "linux"}, Digest: "sha256:" + strings.Repeat("cd", 32),
	}
	own, err := db.Store.UpsertResource(ctx, "team-a", resource, store.OriginPolicy, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, own.ArtifactID)
	require.NotEqual(t, imported, own.ID, "the tenant has a usage of its own")
	require.NotEqual(t, importedArtifact, *own.ArtifactID, "which is no usage of what was imported without a digest")
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{
		ArtifactID: *own.ArtifactID, Datasource: "trivy", Type: scan.FindingTypeVulnerability, Data: vulnerability("CVE-2024-0001", 7.5, "HIGH"),
	}}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	require.Equal(t, "MEDIUM/"+rescoring, effective(own.ID), "the imported rescoring of no tenant decides in the usage of the tenant")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1`, imported),
		"the imported usage has no assessment of the tenant's finding")

	// What the tenant decides for itself changes its own usage alone.
	decided, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
		Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Selector: openssl,
		Scope:         triage.ScopeFor(resource, triage.ScopeSingle),
		ExtraIdentity: resource.ExtraIdentity, Severity: "NONE", Comment: "not reachable for team-a",
	})
	require.NoError(t, err)
	require.Equal(t, "NONE/"+decided.ID, effective(own.ID))
	require.Equal(t, "MEDIUM/"+rescoring, effective(imported), "the imported usage keeps its own assessment")
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM resources WHERE tenant = ''`))
	require.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM resources WHERE tenant = 'team-a'`))
}

// Test_Integration_ImportSourceLogin opens a legacy database whose URL carries no login.
func Test_Integration_ImportSourceLogin(t *testing.T) {
	legacy := legacytest.New(t)
	ctx := t.Context()
	var asked []any
	source, err := importer.OpenSource(ctx, legacy.URL(false), func(_ context.Context, host string, port int, database string) (string, string, error) {
		asked = []any{host, port, database}
		return legacy.Config.User, legacy.Config.Password, nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	require.Equal(t, []any{legacy.Config.Host, legacy.Config.Port, legacy.Config.Database}, asked)
	require.Equal(t, importer.Fingerprint(legacy.Config.Host, legacy.Config.Port, legacy.Config.Database), source.Fingerprint())
	require.Contains(t, source.Name(), legacy.Config.Database)

	t.Run("a login the server refuses", func(t *testing.T) {
		_, err := importer.OpenSource(ctx, legacy.URL(false), func(context.Context, string, int, string) (string, string, error) {
			return legacy.Config.User, "not-" + legacy.Config.Password, nil
		})
		require.ErrorContains(t, err, "connecting to the legacy database")
		require.NotContains(t, err.Error(), legacy.Config.Password)
	})
}
