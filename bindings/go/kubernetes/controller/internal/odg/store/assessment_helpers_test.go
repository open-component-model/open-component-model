package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	amd64 = "linux/amd64"
	arm64 = "linux/arm64"
	day   = 24 * time.Hour
)

// defaultPolicy is the built-in triage policy: vulnerabilities, with CRITICAL and HIGH
// due after 30 days, MEDIUM after 90 and LOW after 120.
func defaultPolicy(t *testing.T) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	return policy
}

// policyOf loads finding configurations written in YAML beside the built-in ones and
// makes a policy of them and the external sources.
func policyOf(t *testing.T, extra string, external ...triage.ExternalSource) triage.Policy {
	t.Helper()
	cfgs := triage.DefaultConfig()
	if extra != "" {
		more, err := triage.Load(strings.NewReader(extra))
		require.NoError(t, err)
		cfgs = append(cfgs, more...)
	}
	policy, err := triage.NewPolicy(cfgs, external)
	require.NoError(t, err)
	return policy
}

// inForce puts a policy in force on a database: the first one directly, every further
// one through an activation that runs here.
func inForce(t *testing.T, db *storetest.DB, policy triage.Policy) {
	t.Helper()
	ctx := t.Context()
	active, err := db.Store.EnsureTriagePolicy(ctx, policy, "test")
	require.NoError(t, err)
	if active.Hash == policy.Hash {
		return
	}
	_, err = db.Store.ActivateTriagePolicy(ctx, policy.Hash, "tester", "")
	require.NoError(t, err)
	operation, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "test", lease)
	require.NoError(t, err)
	require.NotNil(t, operation)
	require.NoError(t, db.Store.RunActivation(ctx, operation, store.ActivationOptions{}))
}

// newTriageDB returns a database with the built-in policy in force.
func newTriageDB(t *testing.T) *storetest.DB {
	t.Helper()
	db := storetest.New(t)
	inForce(t, db, defaultPolicy(t))
	return db
}

// vuln is a vulnerability of a package version with a CVSS score.
func vuln(pkg, id string, score float64) scan.VulnerabilityFinding {
	return scan.VulnerabilityFinding{
		PackageName: pkg, PackageVersion: "1.0.0", PURL: "pkg:apk/alpine/" + pkg + "@1.0.0", CVE: id,
		CVSSScore: &score, CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", RatingSource: "nvd",
	}
}

// unscored is a vulnerability that carries a severity literal instead of a score.
func unscored(pkg, id, severity string) scan.VulnerabilityFinding {
	return scan.VulnerabilityFinding{PackageName: pkg, PackageVersion: "1.0.0", CVE: id, Severity: severity}
}

// result is the result of one platform.
func result(platform string, findings ...scan.VulnerabilityFinding) scan.PlatformResult {
	return scan.PlatformResult{Platform: platform, Vulnerabilities: findings}
}

// reportOf is a report with the given results. It has no times of its own: the database
// stamps it, so no time of the test process is compared with the clock of the database.
func reportOf(results ...scan.PlatformResult) *scan.Report {
	return &scan.Report{
		Target: scan.TargetKindSBOM, Results: results, ScannerVersion: "0.76.2",
		DBUpdatedAt: time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC),
	}
}

// commit commits the report of a match scan by scanner without a task.
func commit(t *testing.T, db *storetest.DB, artifactID int64, scanner string, report *scan.Report) store.CommitScanResult {
	t.Helper()
	res, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
		ArtifactID: artifactID, Scanner: scanner, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: report,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	})
	require.NoError(t, err)
	return res
}

// selected makes a policy of the tenant select the resources.
func selected(t *testing.T, db *storetest.DB, policyID, tenant string, resourceIDs ...int64) {
	t.Helper()
	putPolicy(t, db, policyID, tenant)
	setResources(t, db, policyID, resourceIDs...)
}

// count returns the count a query yields.
func count(t *testing.T, db *storetest.DB, query string, args ...any) int {
	t.Helper()
	return storetest.Value[int](t, db, query, args...)
}

// written is a fingerprint of the rows of a table that changes whenever a row is
// inserted or written again.
func written(t *testing.T, db *storetest.DB, table string) string {
	t.Helper()
	return storetest.Value[string](t, db,
		`SELECT count(*)::text || ':' || COALESCE(string_agg(tableoid::text || ctid::text || xmin::text, ',' ORDER BY tableoid, ctid), '') FROM `+table)
}

// today is the day of the database, in UTC.
func today(t *testing.T, db *storetest.DB) time.Time {
	t.Helper()
	return storetest.Value[time.Time](t, db, `SELECT (now() AT TIME ZONE 'utc')::date::timestamp AT TIME ZONE 'utc'`).UTC()
}

// history is how the times of what a table recorded are moved an hour into the past.
var history = map[string]string{
	"events":               `UPDATE events SET at = at - interval '1 hour'`,
	"findings":             `UPDATE findings SET first_seen_at = first_seen_at - interval '1 hour', last_seen_at = last_seen_at - interval '1 hour', resolved_at = resolved_at - interval '1 hour'`,
	"scans":                `UPDATE scans SET started_at = started_at - interval '1 hour', finished_at = finished_at - interval '1 hour'`,
	"artifact_scans":       `UPDATE artifact_scans SET last_finished_at = last_finished_at - interval '1 hour', last_succeeded_at = last_succeeded_at - interval '1 hour'`,
	"external_assessments": `UPDATE external_assessments SET observed_at = observed_at - interval '1 hour'`,
	"assessments":          `UPDATE assessments SET updated_at = updated_at - interval '1 hour'`,
}

// age moves what the tables recorded so far an hour into the past, so that what the
// test does next is later by a margin no step of the database clock can undo. The
// order of what was recorded stays as it is.
func age(t *testing.T, db *storetest.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		statement, ok := history[table]
		require.True(t, ok, "no history in table %s", table)
		db.Exec(t, statement)
	}
}

// chapter ends a chapter of a test: everything recorded so far is aged by an hour, and
// the instant returned lies half an hour after it and half an hour before whatever is
// recorded next. It is the "then" of a later look at the past. A test has one chapter:
// a second one would age what the first instant is meant to precede.
func chapter(t *testing.T, db *storetest.DB) time.Time {
	t.Helper()
	age(t, db, "events", "findings", "scans", "artifact_scans", "external_assessments", "assessments")
	return db.Now(t).Add(-30 * time.Minute)
}

// assessments lists the open assessments of resources in the order of the list.
func assessments(t *testing.T, db *storetest.DB, resourceIDs ...int64) []store.Assessment {
	t.Helper()
	list, next, err := db.Store.ListAssessments(t.Context(), store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: resourceIDs}, store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Empty(t, next)
	return list
}

// effective maps the id of the vulnerability of each assessment to its effective
// severity.
func effective(t *testing.T, list []store.Assessment) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, a := range list {
		out[cveOf(t, a.Finding)] = a.EffectiveSeverity
	}
	return out
}

// cveOf returns the id of the vulnerability a finding is.
func cveOf(t *testing.T, f store.Finding) string {
	t.Helper()
	_, id, ok := strings.Cut(f.Key, "|1.0.0|")
	require.True(t, ok, "key %q", f.Key)
	return id
}

// eventKinds returns how many events of each kind there are.
func eventKinds(t *testing.T, db *storetest.DB) map[string]int {
	t.Helper()
	rows, err := db.Pool.Query(t.Context(), `SELECT kind, count(*) FROM events GROUP BY kind`)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		require.NoError(t, rows.Scan(&kind, &n))
		out[kind] = n
	}
	require.NoError(t, rows.Err())
	return out
}
