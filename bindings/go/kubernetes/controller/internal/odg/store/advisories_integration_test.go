package store_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestSplitFinding(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		findingType scan.FindingType
		data        map[string]any
		occurrence  []string
		advisory    []string
		id          string
	}{
		"a vulnerability as a scanner reports it": {
			findingType: scan.FindingTypeVulnerability,
			data: map[string]any{
				"package_name": "openssl", "package_version": "1.0.0", "purl": "pkg:apk/alpine/openssl@1.0.0", "cve": "CVE-1",
				"aliases": []any{"GHSA-1"}, "cvss_score": 9.8, "cvss": map[string]any{"access_vector": "N"}, "rating_source": "nvd",
				"summary": "text", "recommendation": nil, "urls": []any{},
			},
			occurrence: []string{"package_name", "package_version", "purl"},
			advisory:   []string{"aliases", "cve", "cvss", "cvss_score", "rating_source", "recommendation", "summary", "urls"},
			id:         "CVE-1",
		},
		"a vulnerability without a score has the literal of its source": {
			findingType: scan.FindingTypeVulnerability,
			data:        map[string]any{"package_name": "zlib", "cve": "CVE-2", "cvss_score": nil, "severity": "HIGH"},
			occurrence:  []string{"package_name"},
			advisory:    []string{"cve", "cvss_score", "severity"},
			id:          "CVE-2",
		},
		"a vulnerability odg-core stored": {
			findingType: scan.FindingTypeVulnerability,
			data: map[string]any{
				"package_name": "zlib", "package_version": "1", "cve": "CVE-2", "cvss_v3_score": 5.0, "severity": "MEDIUM",
				"base_url": "https://bdba.example.org", "report_url": "https://bdba.example.org/products/1", "product_id": 1.0, "group_id": 2.0,
			},
			occurrence: []string{"base_url", "group_id", "package_name", "package_version", "product_id", "report_url"},
			advisory:   []string{"cve", "cvss_v3_score", "severity"},
			id:         "CVE-2",
		},
		"what a member is, not what it holds, decides": {
			findingType: scan.FindingTypeVulnerability,
			data:        map[string]any{"cve": 7.0, "summary": map[string]any{"package_name": "x"}, "package_name": nil},
			occurrence:  []string{"package_name"},
			advisory:    []string{"cve", "summary"},
		},
		"a finding of another type is kept whole": {
			findingType: triage.FindingTypeLicense,
			data:        map[string]any{"package_name": "zlib", "license": map[string]any{"name": "Zlib"}, "cve": "CVE-1", "severity": "LOW", "summary": "x"},
			occurrence:  []string{"cve", "license", "package_name", "severity", "summary"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			given := maps.Clone(tc.data)
			occurrence, advisory, id := store.SplitFinding(tc.findingType, tc.data)
			assert.Equal(t, given, tc.data, "the data is left as it is")
			assert.Equal(t, tc.occurrence, slices.Sorted(maps.Keys(occurrence)))
			assert.Equal(t, tc.id, id)
			if tc.advisory == nil {
				assert.Nil(t, advisory)
			} else {
				assert.Equal(t, tc.advisory, slices.Sorted(maps.Keys(advisory)))
			}
			// The two parts are the data, member for member.
			together := maps.Clone(occurrence)
			for member, value := range advisory {
				require.NotContains(t, together, member)
				together[member] = value
			}
			assert.Equal(t, given, together)
		})
	}
}

// stored is a finding as its row holds it: the members that are kept with it and the
// row of its advisory.
type stored struct {
	members  []string
	advisory *int64
}

// storedFinding reads the row of a finding.
func storedFinding(t *testing.T, db *storetest.DB, id int64) stored {
	t.Helper()
	var (
		data []byte
		out  stored
	)
	require.NoError(t, db.Pool.QueryRow(t.Context(), `SELECT data, advisory_ref FROM findings WHERE id = $1`, id).Scan(&data, &out.advisory))
	var members map[string]any
	require.NoError(t, json.Unmarshal(data, &members))
	out.members = slices.Sorted(maps.Keys(members))
	return out
}

// reported reads a finding the way everything outside the store does and returns its
// data.
func reported(t *testing.T, db *storetest.DB, artifactID int64, datasource, key string) (int64, map[string]any) {
	t.Helper()
	finding, err := db.Store.FindFinding(t.Context(), artifactID, datasource, scan.FindingTypeVulnerability, key)
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, json.Unmarshal(finding.Data, &data))
	return finding.ID, data
}

// An advisory is one row for everything that reports its content, a finding references
// the row its own last report named, and no row is ever changed or removed.
func Test_Integration_Advisories(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	first, second := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.0.0", "other", 2))
	selected(t, db, "app", "", first.ID, second.ID)
	advisories := func() int { return count(t, db, `SELECT count(*) FROM advisories`) }
	occurrence := []string{"package_name", "package_version", "purl"}

	// Two artifacts with the same vulnerability, in different packages: one advisory.
	twice := reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5)))
	require.Equal(t, 2, commit(t, db, *first.ArtifactID, trivy, twice).Opened)
	require.Equal(t, 1, commit(t, db, *second.ArtifactID, trivy, reportOf(result("", vuln("openssl-libs", "CVE-1", 9.8)))).Opened)
	assert.Equal(t, 2, advisories())
	openssl, data := reported(t, db, *first.ArtifactID, trivy, "openssl|1.0.0|CVE-1")
	libs, libsData := reported(t, db, *second.ArtifactID, trivy, "openssl-libs|1.0.0|CVE-1")
	assert.Equal(t, occurrence, storedFinding(t, db, openssl).members)
	require.NotNil(t, storedFinding(t, db, openssl).advisory)
	assert.Equal(t, storedFinding(t, db, openssl).advisory, storedFinding(t, db, libs).advisory, "the findings share the advisory")
	assert.Equal(t, "openssl", data["package_name"])
	assert.Equal(t, "openssl-libs", libsData["package_name"])
	delete(data, "package_name")
	delete(data, "purl")
	delete(libsData, "package_name")
	delete(libsData, "purl")
	assert.Equal(t, data, libsData, "and read the same apart from the package")
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM advisories WHERE data ?| ARRAY['package_name', 'package_version', 'purl']`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM advisories WHERE content_hash <> sha256(convert_to(data::text, 'UTF8'))`))

	// What another scanner says in the same words is its own advisory.
	commit(t, db, *first.ArtifactID, grype, twice)
	assert.Equal(t, 4, advisories())
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM (SELECT 1 FROM advisories GROUP BY advisory_id, data HAVING count(*) = 2) x`))

	// A report that says what the last one said writes nothing but the scan: no finding,
	// no advisory, no event.
	findings, rows, events := written(t, db, "findings"), written(t, db, "advisories"), count(t, db, `SELECT count(*) FROM events`)
	again := commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("zlib", "CVE-2", 5), vuln("openssl", "CVE-1", 9.8))))
	assert.True(t, again.Unchanged)
	assert.Equal(t, findings, written(t, db, "findings"))
	assert.Equal(t, rows, written(t, db, "advisories"))
	assert.Equal(t, events, count(t, db, `SELECT count(*) FROM events`))
	// Nor does one that is compared finding by finding and has nothing new to say.
	db.Exec(t, `UPDATE artifact_scans SET last_report_hash = NULL WHERE artifact_id = $1 AND scanner = $2`, *first.ArtifactID, trivy)
	again = commit(t, db, *first.ArtifactID, trivy, twice)
	assert.False(t, again.Unchanged)
	assert.Zero(t, again.Opened+again.Changed+again.Reopened+again.Resolved)
	assert.Equal(t, findings, written(t, db, "findings"))
	assert.Equal(t, rows, written(t, db, "advisories"))
	assert.Equal(t, events, count(t, db, `SELECT count(*) FROM events`))

	// The scanner rates the vulnerability again, and the first artifact is scanned: its
	// finding references another advisory from then on, which is a change of the finding
	// with the data as it was in its event. The finding of the other artifact says what
	// its own last report said, and nothing of it was written or assessed.
	shared := *storedFinding(t, db, libs).advisory
	otherAssessments := written(t, db, `assessments WHERE resource_id = `+strconv.FormatInt(second.ID, 10))
	rated := commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 7.5), vuln("zlib", "CVE-2", 5))))
	assert.Equal(t, 1, rated.Changed)
	assert.Equal(t, 5, advisories())
	_, data = reported(t, db, *first.ArtifactID, trivy, "openssl|1.0.0|CVE-1")
	_, libsData = reported(t, db, *second.ArtifactID, trivy, "openssl-libs|1.0.0|CVE-1")
	assert.InDelta(t, 7.5, data["cvss_score"], 0)
	assert.InDelta(t, 9.8, libsData["cvss_score"], 0)
	moved := *storedFinding(t, db, openssl).advisory
	assert.NotEqual(t, shared, moved)
	assert.Equal(t, shared, *storedFinding(t, db, libs).advisory)
	assert.Equal(t, rows, written(t, db, `advisories WHERE id <> `+strconv.FormatInt(moved, 10)), "no advisory is changed")
	assert.Equal(t, otherAssessments, written(t, db, `assessments WHERE resource_id = `+strconv.FormatInt(second.ID, 10)))
	assert.Equal(t, map[string]string{"CVE-1": "HIGH", "CVE-2": "MEDIUM"}, effective(t, assessments(t, db, first.ID)))
	assert.Equal(t, map[string]string{"CVE-1": "CRITICAL"}, effective(t, assessments(t, db, second.ID)))
	var before struct {
		Data      map[string]any `json:"data"`
		Platforms []string       `json:"platforms"`
	}
	require.NoError(t, json.Unmarshal(storetest.Value[[]byte](t, db,
		`SELECT data FROM events WHERE kind = 'finding.changed' AND finding_id = $1 ORDER BY id DESC LIMIT 1`, openssl), &before))
	assert.InDelta(t, 9.8, before.Data["cvss_score"], 0)
	assert.Equal(t, "openssl", before.Data["package_name"])
	assert.Len(t, before.Data, len(data), "the event holds the finding as it was, whole")

	// The rating is taken back: the advisory that says so is there, and is used again.
	// The one nobody references any more stays.
	back := commit(t, db, *first.ArtifactID, trivy, twice)
	assert.Equal(t, 1, back.Changed)
	assert.Equal(t, 5, advisories())
	assert.Equal(t, shared, *storedFinding(t, db, openssl).advisory)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM advisories a WHERE NOT EXISTS (SELECT 1 FROM findings f WHERE f.advisory_ref = a.id)`))

	// The other artifact moves with its own report, and only what is said about the
	// occurrence changes when only that does.
	commit(t, db, *second.ArtifactID, trivy, reportOf(result("", vuln("openssl-libs", "CVE-1", 7.5))))
	assert.Equal(t, moved, *storedFinding(t, db, libs).advisory)
	assert.Equal(t, 5, advisories())
	elsewhere := vuln("openssl-libs", "CVE-1", 7.5)
	elsewhere.PURL = "pkg:apk/alpine/openssl-libs@1.0.0?arch=aarch64"
	assert.Equal(t, 1, commit(t, db, *second.ArtifactID, trivy, reportOf(result("", elsewhere))).Changed)
	assert.Equal(t, moved, *storedFinding(t, db, libs).advisory)
	assert.Equal(t, 5, advisories())

	// A finding that is resolved keeps its advisory, and reads as it did.
	gone := commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("zlib", "CVE-2", 5))))
	assert.Equal(t, 1, gone.Resolved)
	assert.Equal(t, shared, *storedFinding(t, db, openssl).advisory)
	_, data = reported(t, db, *first.ArtifactID, trivy, "openssl|1.0.0|CVE-1")
	assert.InDelta(t, 9.8, data["cvss_score"], 0)
	assert.Equal(t, 5, advisories())

	// Findings that are uploaded are divided the same way, under their own datasource;
	// findings of other types are kept whole.
	const bdba = "bdba"
	uploads := []store.FindingUpload{
		{
			ArtifactID: *first.ArtifactID, Datasource: bdba, Type: scan.FindingTypeVulnerability,
			Data: map[string]any{
				"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_v3_score": 9.8, "severity": "CRITICAL",
				"report_url": "https://bdba.example.org/products/1",
			},
		},
		{
			ArtifactID: *second.ArtifactID, Datasource: bdba, Type: scan.FindingTypeVulnerability,
			Data: map[string]any{
				"package_name": "openssl-libs", "package_version": "1.0.0", "cve": "CVE-1", "cvss_v3_score": 9.8, "severity": "CRITICAL",
				"report_url": "https://bdba.example.org/products/2",
			},
		},
		{
			ArtifactID: *second.ArtifactID, Datasource: bdba, Type: triage.FindingTypeLicense,
			Data: map[string]any{"package_name": "zlib", "package_version": "1.0.0", "license": map[string]any{"name": "Zlib"}, "severity": "LOW"},
		},
	}
	refs, _, err := db.Store.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	assert.Equal(t, 6, advisories(), "one advisory for the two uploads")
	assert.Equal(t, []string{"package_name", "package_version", "report_url"}, storedFinding(t, db, refs[0].ID).members)
	assert.Equal(t, storedFinding(t, db, refs[0].ID).advisory, storedFinding(t, db, refs[1].ID).advisory)
	assert.Equal(t, stored{members: []string{"license", "package_name", "package_version", "severity"}}, storedFinding(t, db, refs[2].ID))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM advisories WHERE datasource = $1 AND advisory_id = 'CVE-1' AND data ? 'cvss_v3_score'`, bdba))
	// The same uploads again write nothing; another address of the report is a change of
	// the finding and no new advisory.
	findings, rows = written(t, db, "findings"), written(t, db, "advisories")
	refs, _, err = db.Store.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	for _, ref := range refs {
		assert.False(t, ref.Opened || ref.Changed || ref.Reopened)
	}
	assert.Equal(t, findings, written(t, db, "findings"))
	uploads[0].Data["report_url"] = "https://bdba.example.org/products/3"
	refs, _, err = db.Store.UpsertFindings(ctx, uploads[:1], store.UpsertFindingsOptions{})
	require.NoError(t, err)
	assert.True(t, refs[0].Changed)
	assert.Equal(t, rows, written(t, db, "advisories"))

	// Nothing references an advisory that does not exist, and every vulnerability has one.
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM findings f
		WHERE (f.type = 'finding/vulnerability') <> EXISTS (SELECT 1 FROM advisories a WHERE a.id = f.advisory_ref)`))
}

// Two reports that bring the same advisory at the same time store it once: the second
// waits for the transaction of the first to end, and uses its row when that transaction
// committed and stores its own when it did not.
func Test_Integration_AdvisoryOfTwoCommits(t *testing.T) {
	t.Parallel()
	for name, commits := range map[string]bool{"the first commits": true, "the first is rolled back": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := newTriageDB(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			first, second := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.0.0", "other", 2))
			selected(t, db, "app", "", first.ID, second.ID)
			params := func(artifactID int64, pkg string) store.CommitScanParams {
				return store.CommitScanParams{
					ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
					Report: reportOf(result("", vuln(pkg, "CVE-1", 9.8), vuln(pkg, "CVE-2", 5))),
				}
			}

			// The first report is written and its transaction stays open.
			errRolledBack := errors.New("rolled back")
			reportWritten, release, firstDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			// Not left blocked when the test fails before it releases.
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			go func() {
				firstDone <- db.Store.InTx(ctx, func(tx *store.Tx) error {
					if _, err := tx.CommitScan(ctx, params(*first.ArtifactID, "openssl")); err != nil {
						return err
					}
					close(reportWritten)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					if !commits {
						return errRolledBack
					}
					return nil
				})
			}()
			select {
			case <-reportWritten:
			case err := <-firstDone:
				require.FailNow(t, "the first report was not written", "%v", err)
			}

			// The second one brings the same advisories and waits for the first.
			secondDone := make(chan error, 1)
			go func() {
				_, err := db.Store.CommitScan(ctx, params(*second.ArtifactID, "openssl-libs"))
				secondDone <- err
			}()
			require.NoError(t, waitBlocked(ctx, db, 1))
			select {
			case err := <-secondDone:
				require.FailNow(t, "the second report did not wait", "%v", err)
			default:
			}
			close(release)
			err := <-firstDone
			if commits {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errRolledBack)
			}
			require.NoError(t, <-secondDone)

			assert.Zero(t, db.Store.Retried())
			assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM advisories`), "each advisory once")
			want := 2
			if commits {
				want = 4
			}
			assert.Equal(t, want, count(t, db, `SELECT count(*) FROM findings f JOIN advisories a ON a.id = f.advisory_ref`))
			assert.Equal(t, 2, count(t, db, `SELECT count(DISTINCT advisory_ref) FROM findings`))
			_, data := reported(t, db, *second.ArtifactID, trivy, "openssl-libs|1.0.0|CVE-1")
			assert.InDelta(t, 9.8, data["cvss_score"], 0)
			assert.Equal(t, "openssl-libs", data["package_name"])
		})
	}
}
