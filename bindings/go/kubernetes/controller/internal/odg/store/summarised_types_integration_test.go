package store_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The finding types a datasource has assessed findings of are read from the summaries of
// the resources: per datasource, sorted, whichever tenant's usage a finding is about,
// and still there when the findings are resolved.
func Test_Integration_SummarisedTypes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := storetest.New(t)
	inForce(t, db, policyOf(t, sastConfiguration))

	const (
		asked  = "trivy"
		pushed = "ci"
		other  = "codescan"
		silent = "never-pushed"
	)
	everyone := []string{asked, pushed, other, silent}
	types := func(datasources ...string) map[string][]scan.FindingType {
		t.Helper()
		read, err := db.Store.SummarisedTypes(ctx, datasources)
		require.NoError(t, err)
		return read
	}
	push := func(artifactID int64, scanner string, report *scan.Report) {
		t.Helper()
		_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: artifactID, Scanner: scanner, Kind: store.ScanKindPush, Report: report,
		})
		require.NoError(t, err)
	}
	sast := scan.Finding{
		Type: "finding/sast",
		Data: jsontext.Value(`{"sast_status":"no-linter","sub_type":"local-linting","severity":"BLOCKER"}`),
	}

	first := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
	second := upsertIn(t, db, "team-b", usage("1.0.0", "other", 2))
	unused := storetest.Value[int64](t, db, `INSERT INTO artifacts (digest) VALUES ($1) RETURNING id`, digest(3))

	assert.Empty(t, types(everyone...), "nothing is assessed yet")
	assert.Empty(t, types(), "and nobody is asked about")

	commit(t, db, *first.ArtifactID, asked, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	push(*first.ArtifactID, pushed, reportOf(result("", vuln("zlib", "CVE-2", 5.0))))
	push(*second.ArtifactID, pushed, reportOf(scan.PlatformResult{Other: []scan.Finding{sast}}))
	push(*second.ArtifactID, other, reportOf(scan.PlatformResult{Other: []scan.Finding{sast}}))
	// An artifact no resource is: the finding is kept and nobody assesses it.
	push(unused, silent, reportOf(result("", vuln("musl", "CVE-3", 7.5))))

	want := map[string][]scan.FindingType{
		asked:  {scan.FindingTypeVulnerability},
		pushed: {"finding/sast", scan.FindingTypeVulnerability},
		other:  {"finding/sast"},
	}
	assert.Equal(t, want, types(everyone...), "per datasource, sorted, over the usages of every tenant")
	assert.Equal(t, map[string][]scan.FindingType{pushed: want[pushed]}, types(pushed, silent), "only who is asked about")

	// Reports that hold nothing resolve what the scanners found before.
	push(*first.ArtifactID, pushed, reportOf(result("")))
	push(*second.ArtifactID, pushed, reportOf(result("")))
	require.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments WHERE datasource = $1 AND state = 'open'`, pushed))
	assert.Equal(t, want, types(everyone...), "a type stays when the last finding of it is resolved")
}
