package odg_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacytest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// TestImportLegacyArguments pins what the import command refuses before it opens
// anything.
func TestImportLegacyArguments(t *testing.T) {
	_, err := odg(t, "import-legacy")
	require.ErrorContains(t, err, "--from <url of the legacy database> is required")
	_, err = odg(t, "import-legacy", "--from", "postgres://legacy/delivery", "--batch-size", "0")
	require.ErrorContains(t, err, "--batch-size must be at least 1")
	_, err = odg(t, "import-legacy", "--from", "postgres://legacy/delivery", "--batch-size", "1000000")
	require.ErrorContains(t, err, "--batch-size is too large")
	_, err = odg(t, "import-legacy", "--from", "postgres://legacy/delivery", "now")
	require.ErrorContains(t, err, "unknown command")
	_, err = odg(t, "import-legacy", "--from", "postgres://legacy/delivery")
	require.ErrorContains(t, err, "--ocm-config <file> is required")

	help, err := odg(t, "import-legacy", "--help")
	require.NoError(t, err)
	for _, flag := range []string{"--from", "--batch-size", "--dry-run", "--force"} {
		require.Contains(t, help, flag)
	}
}

// line returns the fields of the line of a report that starts with the given word.
func line(t *testing.T, report, first string) []string {
	t.Helper()
	for row := range strings.Lines(report) {
		if fields := strings.Fields(row); len(fields) > 0 && fields[0] == first {
			return fields
		}
	}
	require.FailNow(t, "the report has no line for "+first, report)
	return nil
}

// Test_Integration_LegacyImport imports the database of an odg-core installation with
// the command of the binary: what becomes of its rows, that an import which is killed
// continues, and that a database is imported once.
func Test_Integration_LegacyImport(t *testing.T) {
	db := storetest.NewEmpty(t)
	legacy := legacytest.New(t)
	// The URL of the legacy database carries no login: it comes from the credentials.
	from := legacy.URL(false)
	config := configFile(t, append(serviceEntries(t, db, "scheduler"), credentialsEntry(legacy.Config))...)
	withoutLegacyLogin := configFile(t, serviceEntries(t, db, "scheduler")...)

	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	image := func(row legacytest.Row) legacytest.Row {
		row.ComponentName, row.ComponentVersion = "example.org/app", "1.0.0"
		row.ArtefactKind, row.ArtefactName, row.ArtefactVersion, row.ArtefactType = "resource", "image", "1.0.0", "ociImage"
		return row
	}
	rescoring := func(severity, user string) map[string]any {
		return map[string]any{
			"finding":         map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"},
			"referenced_type": "finding/vulnerability", "severity": severity,
			"user": map[string]any{"username": user, "type": "user"}, "matching_rules": []any{"custom-rescoring"}, "comment": "by " + user,
		}
	}
	legacy.Insert(t,
		image(legacytest.Row{
			Type: "finding/vulnerability", Datasource: "bdba", CreatedAt: now.Add(-100 * day), UpdatedAt: now.Add(-3 * day),
			DiscoveryDate: now.Add(-100 * day).Truncate(day), AllowedProcessingTime: "2592000s",
			Data: map[string]any{"severity": "CRITICAL", "package_name": "openssl", "package_version": "1.1.1", "cve": "CVE-2024-0001", "cvss_score": 9.8},
		}),
		// A newer rescoring for everything, and an older one for the artefact.
		legacytest.Row{Type: "rescorings", Datasource: "delivery-dashboard", CreatedAt: now.Add(-10 * day), Data: rescoring("NONE", "newer")},
		legacytest.Row{
			Type: "rescorings", Datasource: "delivery-dashboard", CreatedAt: now.Add(-50 * day), Data: rescoring("MEDIUM", "older"),
			ComponentName: "example.org/app", ArtefactKind: "resource", ArtefactName: "image", ArtefactType: "ociImage",
		},
		image(legacytest.Row{
			Type: "meta/artefact_scan_info", Datasource: "bdba", CreatedAt: now.Add(-100 * day), UpdatedAt: now.Add(-3 * day),
			Data: map[string]any{"report_url": "https://bdba.example.org/products/7"},
		}),
		image(legacytest.Row{
			Type: "meta/responsibles", Datasource: "responsibles", CreatedAt: now.Add(-90 * day),
			Data: map[string]any{"referenced_type": "finding/vulnerability", "responsibles": []any{}},
		}),
	)

	t.Run("the command needs a migrated database and says so", func(t *testing.T) {
		_, err := odg(t, "--ocm-config", config, "import-legacy", "--from", from)
		require.ErrorContains(t, err, `run "odg migrate"`)
	})
	_, err := odg(t, "--ocm-config", config, "migrate")
	require.NoError(t, err)
	database := openStore(t, db)
	pool, err := storetest.OpenPool(t.Context(), db, 2)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	count := func(sql string, args ...any) (n int) {
		require.NoError(t, pool.QueryRow(t.Context(), sql, args...).Scan(&n))
		return n
	}
	tables := []string{
		"resources", "artifacts", "findings", "finding_lineage", "rescorings", "assessments", "scans", "artifact_scans",
		"legacy_metadata", "events", "operations", "triage_policies", "scans_default", "events_default",
	}
	snapshot := func() map[string]int {
		counts := map[string]int{}
		for _, table := range tables {
			counts[table] = count(`SELECT count(*) FROM ` + table)
		}
		return counts
	}

	t.Run("without credentials for a legacy database whose URL has no login it does not start", func(t *testing.T) {
		_, err := odg(t, "--ocm-config", withoutLegacyLogin, "import-legacy", "--from", from, "--dry-run")
		require.ErrorContains(t, err, "legacy database: no credentials for PostgreSQL database")
		require.ErrorContains(t, err, legacy.Config.Database)
	})

	t.Run("a dry run prints what an import would count and writes nothing", func(t *testing.T) {
		before := snapshot()
		out, err := odg(t, "--ocm-config", config, "import-legacy", "--from", from, "--dry-run")
		require.NoError(t, err)
		require.Contains(t, out, "(dry run: nothing was written)")
		require.Equal(t, []string{"finding/vulnerability", "1", "1", "0"}, line(t, out, "finding/vulnerability"))
		require.Equal(t, []string{"rescorings", "2", "2", "0"}, line(t, out, "rescorings"))
		require.Equal(t, []string{"total", "5", "5", "0"}, line(t, out, "total"))
		require.Equal(t, before, snapshot())
		require.Zero(t, before["triage_policies"], "not even a triage policy was stored")
	})

	t.Run("an import that is killed after its first batch continues when the command is run", func(t *testing.T) {
		env, err := server.Open(t.Context(), loadConfig(t, config))
		require.NoError(t, err)
		defer func() { require.NoError(t, env.Close()) }()
		proposed, err := server.ProposedTriagePolicy(env.Config)
		require.NoError(t, err)
		_, err = env.Store.EnsureTriagePolicy(t.Context(), proposed, env.Owner)
		require.NoError(t, err)
		source, err := importer.OpenSource(t.Context(), from, func(ctx context.Context, host string, port int, name string) (string, string, error) {
			return server.DatabaseLogin(ctx, env.Credentials, host, port, name)
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, source.Close(context.Background())) }()

		ctx, kill := context.WithCancel(t.Context())
		defer kill()
		_, err = importer.Run(ctx, importer.Options{
			Store: env.Store, Source: source, Owner: env.Owner, BatchSize: 1,
			Progress: func(importer.Progress) { kill() },
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, count(`SELECT count(*) FROM rescorings`), "the first batch is in")
		require.Zero(t, count(`SELECT count(*) FROM findings`))
		require.Equal(t, 1, count(`SELECT count(*) FROM operations WHERE kind = 'legacy_import' AND state = 'running' AND processed = 1`))
	})

	logs := captureLogs(t)
	out, err := odg(t, "--ocm-config", config, "import-legacy", "--from", from, "--batch-size", "2")
	require.NoError(t, err)

	t.Run("the command prints what was imported, of the whole import", func(t *testing.T) {
		require.Contains(t, out, fmt.Sprintf("legacy import of database %q on %s:%d (operation ", legacy.Config.Database, legacy.Config.Host, legacy.Config.Port))
		require.Equal(t, []string{"TYPE", "ROWS", "IMPORTED", "SKIPPED"}, line(t, out, "TYPE"))
		require.Equal(t, []string{"finding/vulnerability", "1", "1", "0"}, line(t, out, "finding/vulnerability"))
		require.Equal(t, []string{"meta/artefact_scan_info", "1", "1", "0"}, line(t, out, "meta/artefact_scan_info"))
		require.Equal(t, []string{"meta/responsibles", "1", "1", "0"}, line(t, out, "meta/responsibles"))
		require.Equal(t, []string{"rescorings", "2", "2", "0"}, line(t, out, "rescorings"), "the one of the killed run is counted")
		require.Equal(t, []string{"total", "5", "5", "0"}, line(t, out, "total"))
		require.Contains(t, out, "findings: 1 new, 0 changed")
		require.Contains(t, out, "assessed: 1 finding(s) in their usages, 1 assessment(s) written, 0 could not be assessed")
		require.Contains(t, out, "legacy effective state: recorded for 1 finding(s), 1 of them rescored in the legacy database")
		require.Contains(t, logs.String(), "legacy import: phase finished")
		require.Contains(t, logs.String(), "phase=legacy_effective")
	})

	t.Run("every row is imported exactly once", func(t *testing.T) {
		require.Equal(t, 1, count(`SELECT count(*) FROM resources WHERE origin = 'import'`))
		require.Equal(t, 1, count(`SELECT count(*) FROM findings`))
		require.Equal(t, 2, count(`SELECT count(*) FROM rescorings`))
		require.Equal(t, 2, count(`SELECT count(*) FROM events WHERE kind = 'rescoring.created'`))
		require.Equal(t, 1, count(`SELECT count(*) FROM scans WHERE kind = 'upload' AND status = 'succeeded'`))
		require.Zero(t, count(`SELECT count(*) FROM scans_default`), "the scan is in the partition of its month")
		require.Equal(t, 1, count(`SELECT count(*) FROM legacy_metadata WHERE type = 'meta/responsibles'`))
		require.Equal(t, 1, count(`SELECT count(*) FROM operations WHERE kind = 'legacy_import'`), "one operation, begun by the run that was killed")
		require.Equal(t, 1, count(`SELECT count(*) FROM operations WHERE kind = 'legacy_import' AND state = 'succeeded' AND processed = total`))
	})

	t.Run("the service decides by scope, and what odg-core decided is recorded", func(t *testing.T) {
		assessments, _, err := database.ListAssessments(t.Context(), store.AssessmentFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, assessments, 1)
		require.Equal(t, "CRITICAL", assessments[0].Severity)
		require.Equal(t, "MEDIUM", assessments[0].EffectiveSeverity, "the rescoring for the artefact, though the one for everything is newer")
		require.Equal(t, now.Add(-100*day).Format(time.DateOnly), assessments[0].DiscoveredAt.Format(time.DateOnly))

		events, _, err := database.ListEvents(t.Context(), store.EventFilter{
			Visible: store.AllTenants(), Kinds: []string{store.EventImportLegacyEffective},
		}, store.Page{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.NotNil(t, events[0].FindingID)
		require.Equal(t, assessments[0].Finding.ID, *events[0].FindingID)
		var legacyState importer.LegacyEffective
		require.NoError(t, json.Unmarshal(events[0].Data, &legacyState))
		require.Equal(t, "NONE", legacyState.EffectiveSeverity, "there the newest rescoring decided")
		require.NotNil(t, legacyState.Rescoring)
		require.Equal(t, triage.ScopeGlobal, legacyState.Rescoring.Scope)
		require.Equal(t, "NONE", legacyState.Rescoring.Severity)
		require.True(t, now.Add(-10*day).Equal(legacyState.Rescoring.CreationDate))
		require.Equal(t, "CRITICAL", legacyState.Severity)
		require.Nil(t, legacyState.DueDate)
	})

	imported := snapshot()
	t.Run("a second run changes nothing and says that the database was imported", func(t *testing.T) {
		again, err := odg(t, "--ocm-config", config, "import-legacy", "--from", from)
		require.NoError(t, err)
		require.Contains(t, again, "already imported: database")
		require.Equal(t, []string{"total", "5", "5", "0"}, line(t, again, "total"))
		require.Equal(t, imported, snapshot())
	})

	t.Run("forced, it is gone over again and what is there stays as it is", func(t *testing.T) {
		forced, err := odg(t, "--ocm-config", config, "import-legacy", "--from", from, "--force")
		require.NoError(t, err)
		require.NotContains(t, forced, "already imported")
		require.Equal(t, []string{"rescorings", "2", "0", "2"}, line(t, forced, "rescorings"))
		require.Contains(t, strings.Join(strings.Fields(forced), " "), "skipped: duplicate 2")
		require.Contains(t, strings.Join(strings.Fields(forced), " "), "skipped: not newer than the recorded scan 1")
		require.Equal(t, []string{"finding/vulnerability", "1", "1", "0"}, line(t, forced, "finding/vulnerability"))
		require.Contains(t, forced, "findings: 0 new, 0 changed")
		after := snapshot()
		for _, table := range tables {
			switch table {
			case "operations":
				require.Equal(t, imported[table]+1, after[table])
			case "events":
				require.Greater(t, after[table], imported[table])
			default:
				require.Equal(t, imported[table], after[table], table)
			}
		}
		require.Equal(t, 2, count(`SELECT count(*) FROM operations WHERE kind = 'legacy_import' AND state = 'succeeded'`))
	})
}

// Test_Integration_LegacyImportThenUpload pins that an entry an extension uploads after
// a migration is the entry that was imported: both are mapped by the same rules and
// kept under the same id, so the upload replaces the imported entry and a query lists
// one.
func Test_Integration_LegacyImportThenUpload(t *testing.T) {
	env := startAPI(t)
	legacy := legacytest.New(t)
	created := env.db.Now(t).Truncate(time.Second).Add(-30 * 24 * time.Hour)
	// What the upload of the tests sends as its entry of type structure_info, as
	// odg-core stored it before the migration, with other licences.
	legacy.Insert(t, legacytest.Row{
		Type: "structure_info", Datasource: "bdba", CreatedAt: created, UpdatedAt: created,
		ComponentName: legacyApp, ComponentVersion: "1.0.0",
		ArtefactKind: "resource", ArtefactName: "img", ArtefactVersion: "1.0.0", ArtefactType: "ociImage",
		Data: map[string]any{
			"package_name": "openssl", "package_version": "1.1.1", "licenses": []any{map[string]any{"name": "imported", "id": nil}},
			"filesystem_paths": []any{},
		},
	})
	source, err := importer.OpenSource(t.Context(), legacy.URL(true), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	report, err := importer.Run(t.Context(), importer.Options{Store: env.store, Source: source, Owner: "test/import-then-upload"})
	require.NoError(t, err)
	require.EqualValues(t, 1, report.Types["structure_info"].Imported)

	img := legacyArtefact(legacyApp, "1.0.0", "img", "1.0.0")
	listed := func() []string {
		t.Helper()
		var licences []string
		for _, entry := range legacyEntries(t, env.legacyQuery("", []string{"structure_info"}, img)) {
			var envelope struct {
				Tenant *string `json:"tenant"`
				Data   struct {
					Licenses []struct {
						Name string `json:"name"`
					} `json:"licenses"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(entry, &envelope))
			require.NotNil(t, envelope.Tenant)
			require.Empty(t, *envelope.Tenant, "what the service only keeps belongs to no tenant")
			require.Len(t, envelope.Data.Licenses, 1)
			licences = append(licences, envelope.Data.Licenses[0].Name)
		}
		return licences
	}
	require.Equal(t, []string{"imported"}, listed(), "the imported entry is answered in the envelope of odg-core")

	answered := env.do("", http.MethodPut, "/artefacts/metadata", legacyFixture(t, "put_metadata.json"))
	require.Equal(t, http.StatusCreated, answered.Status, "%s", answered.Body)
	require.Equal(t, []string{"Apache-2.0"}, listed(), "the upload replaced the imported entry")
	require.EqualValues(t, 1, env.count("legacy_metadata"), "one entry, not two")
}
