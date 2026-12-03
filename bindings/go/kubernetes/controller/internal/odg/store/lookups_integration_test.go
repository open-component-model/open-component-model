package store_test

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func Test_Integration_FindFindingsAndArtifacts(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	first, second := artifact(t, db, 1), artifact(t, db, 2)
	commit(t, db, first, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
	commit(t, db, first, grype, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	commit(t, db, second, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	// One of them is resolved: it is found all the same.
	commit(t, db, first, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))

	key := func(artifactID int64, datasource, pkg, id string) store.FindingKey {
		k, err := triage.ObservationKey(scan.FindingTypeVulnerability, map[string]any{"package_name": pkg, "package_version": "1.0.0", "cve": id})
		require.NoError(t, err)
		return store.FindingKey{ArtifactID: artifactID, Datasource: datasource, Type: scan.FindingTypeVulnerability, Key: k}
	}
	wanted := []store.FindingKey{
		key(second, trivy, "openssl", "CVE-1"),
		key(first, trivy, "zlib", "CVE-2"),
		key(first, grype, "openssl", "CVE-1"),
		key(first, trivy, "zlib", "CVE-2"),         // asked for twice
		key(second, grype, "openssl", "CVE-1"),     // another datasource has it, this one does not
		key(first, trivy, "openssl", "CVE-404"),    // no such finding
		key(first+1000, trivy, "openssl", "CVE-1"), // no such artifact
		{ArtifactID: first, Datasource: trivy, Type: scan.FindingTypeLicense, Key: "openssl|1.0.0|CVE-1"}, // another type
	}
	found, err := db.Store.FindFindings(ctx, wanted)
	require.NoError(t, err)
	require.Len(t, found, 3, "every finding once, the missing ones left out")
	got := map[store.FindingKey]store.Finding{}
	for i, f := range found {
		got[store.FindingKey{ArtifactID: f.ArtifactID, Datasource: f.Datasource, Type: f.Type, Key: f.Key}] = f
		if i > 0 {
			assert.Less(t, found[i-1].ID, f.ID, "ordered by id")
		}
	}
	for _, k := range wanted[:3] {
		single, err := db.Store.FindFinding(ctx, k.ArtifactID, k.Datasource, k.Type, k.Key)
		require.NoError(t, err)
		assert.Equal(t, *single, got[k], "what the lookup of one finding returns")
	}
	assert.NotNil(t, got[wanted[1]].ResolvedAt, "a resolved finding is found")
	assert.Nil(t, got[wanted[0]].ResolvedAt)
	none, err := db.Store.FindFindings(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	artifacts, err := db.Store.GetArtifacts(ctx, []int64{second, first + 1000, first, second})
	require.NoError(t, err)
	require.Len(t, artifacts, 2, "ordered by id, each once, unknown ids left out")
	assert.Equal(t, []int64{first, second}, []int64{artifacts[0].ID, artifacts[1].ID})
	assert.Equal(t, digest(1), artifacts[0].Digest)
	byID, err := db.Store.GetArtifactByID(ctx, second)
	require.NoError(t, err)
	assert.Equal(t, *byID, artifacts[1])
	empty, err := db.Store.GetArtifacts(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func Test_Integration_ClaimOperationBySubject(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	const imports = store.OperationLegacyImport
	create := func(kind store.OperationKind, subject string) *store.Operation {
		created, err := db.Store.CreateOperation(ctx, store.NewOperation{Kind: kind, Subject: subject})
		require.NoError(t, err)
		return created
	}
	// Two imports of two sources, and an activation whose subject reads the same.
	older, mine := create(imports, "source-1"), create(imports, "source-2")
	create(store.OperationTriagePolicyActivation, "source-2")

	_, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "", time.Minute)
	require.Error(t, err, "a claim needs an owner")
	none, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-3", "runner", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none, "no operation for that subject")
	none, err = db.Store.ClaimOperationBySubject(ctx, store.OperationRematchWave, "source-2", "runner", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none, "none of that kind")

	claimed, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "runner-1", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, mine.ID, claimed.ID, "its own operation, not the oldest of the kind")
	assert.Equal(t, store.OperationRunning, claimed.State)
	assert.Equal(t, "runner-1", claimed.LeaseOwner)
	require.NotNil(t, claimed.StartedAt)
	untouched, err := db.Store.GetOperation(ctx, older.ID)
	require.NoError(t, err)
	assert.Equal(t, store.OperationPending, untouched.State)

	again, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "runner-2", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, again, "another runner holds it")

	// Its runner is gone: the operation is taken over where it was.
	require.NoError(t, db.Store.AdvanceOperation(ctx, claimed.ID, "runner-1", store.OperationProgress{Cursor: jsontext.Value(`{"last_id":7}`), Processed: 7}, time.Minute))
	db.Exec(t, `UPDATE operations SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, claimed.ID)
	resumed, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "runner-2", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, mine.ID, resumed.ID)
	assert.Equal(t, "runner-2", resumed.LeaseOwner)
	assert.JSONEq(t, `{"last_id":7}`, string(resumed.Cursor))
	assert.Equal(t, claimed.StartedAt, resumed.StartedAt, "the start is recorded once")

	// A finished operation is not claimed; the next one for the subject is.
	require.NoError(t, db.Store.FinishOperation(ctx, mine.ID, "runner-2", store.OperationSucceeded, ""))
	done, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "runner-3", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, done)
	next := create(imports, "source-2")
	taken, err := db.Store.ClaimOperationBySubject(ctx, imports, "source-2", "runner-3", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, taken)
	assert.Equal(t, next.ID, taken.ID)

	// The claim by kind still takes the oldest of the kind.
	byKind, err := db.Store.ClaimOperation(ctx, []store.OperationKind{imports}, "runner-4", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, byKind)
	assert.Equal(t, older.ID, byKind.ID)
}

// A report or a finding that cannot be stored because of what it says is refused with an
// error that says so, before anything is written.
func Test_Integration_RefusedForContent(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	ref := upsert(t, db, usage("1.0.0", "img", 1))
	artifactID := *ref.ArtifactID
	untouched := func(t *testing.T) {
		t.Helper()
		for _, table := range []string{"scans", "artifact_scans", "findings", "assessments", "events WHERE kind LIKE 'finding.%'"} {
			assert.Zero(t, count(t, db, `SELECT count(*) FROM `+table), table)
		}
	}
	unkeyed := scan.VulnerabilityFinding{PackageVersion: "1", CVE: "CVE-1", CVSSScore: new(1.0)}
	reports := map[string]*scan.Report{
		"a vulnerability without a package": reportOf(result("", vuln("openssl", "CVE-1", 9.8), unkeyed)),
		"a finding without a type":          reportOf(scan.PlatformResult{Other: []scan.Finding{{Data: jsontext.Value(`{"severity":"HIGH"}`)}}}),
		"a finding whose data is no object": reportOf(scan.PlatformResult{Other: []scan.Finding{{Type: triage.FindingTypeSAST, Data: jsontext.Value(`[1]`)}}}),
	}
	for name, report := range reports {
		t.Run(name, func(t *testing.T) {
			params := store.CommitScanParams{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindPush, Report: report}
			_, err := db.Store.CommitScan(ctx, params)
			var refused *store.ReportError
			require.ErrorAs(t, err, &refused, "the error says that the report is refused for its content")
			require.ErrorIs(t, err, store.ErrFindingNotKeyed)
			require.ErrorIs(t, refused.Err, store.ErrFindingNotKeyed, "and names the cause")
			assert.Contains(t, err.Error(), "the report is refused")
			untouched(t)

			// In a transaction the refusal leaves the transaction usable, and committing the
			// same report again is refused again.
			require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
				if _, err := tx.CommitScan(ctx, params); !errors.As(err, &refused) {
					return fmt.Errorf("committing the report again: %w", err)
				}
				_, err := tx.GetArtifactByID(ctx, artifactID)
				return err
			}))
			untouched(t)
		})
	}

	t.Run("other errors of a commit are not about the content", func(t *testing.T) {
		good := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		var refused *store.ReportError
		_, err := db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: artifactID + 1000, Scanner: trivy, Kind: store.ScanKindPush, Report: good})
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.NotErrorAs(t, err, &refused)
		_, err = db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindUpload, Report: good})
		require.Error(t, err)
		assert.NotErrorAs(t, err, &refused, "a mistake of the caller, not of the report")
		_, err = db.Store.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: good, Task: &store.TaskLease{ID: 4711, Owner: "nobody"},
		})
		require.ErrorIs(t, err, store.ErrLeaseLost)
		assert.NotErrorAs(t, err, &refused)
		untouched(t)
	})

	t.Run("an uploaded finding that cannot be keyed", func(t *testing.T) {
		upload := func(data map[string]any) error {
			_, _, err := db.Store.UpsertFindings(ctx, []store.FindingUpload{
				{ArtifactID: artifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability, Data: map[string]any{
					"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_score": 9.8,
				}},
				{ArtifactID: artifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability, Data: data},
			}, store.UpsertFindingsOptions{})
			return err
		}
		err := upload(map[string]any{"package_version": "1.0.0", "cve": "CVE-2", "cvss_score": 5.0})
		require.ErrorIs(t, err, store.ErrFindingNotKeyed)
		assert.Contains(t, err.Error(), "finding 1", "the error names the finding")
		var refused *store.ReportError
		assert.NotErrorAs(t, err, &refused, "there is no report")
		untouched(t)
		require.NoError(t, upload(map[string]any{"package_name": "zlib", "package_version": "1.0.0", "cve": "CVE-2", "cvss_score": 5.0}))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM findings`))
	})
}

func Test_Integration_ExpandedGeneration(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	put := func(spec string) *store.Policy {
		policy, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{ID: "p", Tenant: "team-a", Spec: jsontext.Value(spec)})
		require.NoError(t, err)
		return policy
	}
	// since lists the ids of the policies whose revision is greater, and returns the
	// policy p when it is among them.
	since := func(revision int64) *store.Policy {
		policies, _, err := db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: store.AllTenants(), SinceRevision: &revision}, store.Page{})
		require.NoError(t, err)
		for i := range policies {
			if policies[i].ID == "p" {
				return &policies[i]
			}
		}
		return nil
	}
	expand := func(t *testing.T, errText string) *store.Policy {
		t.Helper()
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '1 minute' WHERE id = 'p'`)
		claimed, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.NoError(t, db.Store.FinishExpansion(ctx, "p", claimed.Generation, 0, db.Now(t).Add(time.Hour), errText))
		after, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		return after
	}

	created := put(`{"component":"example.org/app","rescan_interval":"24h"}`)
	assert.EqualValues(t, 1, created.Generation)
	assert.Zero(t, created.ExpandedGeneration, "nothing was expanded yet")

	first := expand(t, "")
	assert.EqualValues(t, 1, first.ExpandedGeneration)
	assert.Positive(t, first.SummaryRevision, "the first finished expansion is news")
	assert.Zero(t, first.SummaryGeneration, "and nothing was summarised yet")
	_, summaryChanged := summarise(t, db, "p", `{"resources":0}`)
	assert.True(t, summaryChanged)
	settled, err := db.Store.GetPolicy(ctx, "p")
	require.NoError(t, err)
	assert.EqualValues(t, 1, settled.SummaryGeneration, "the summary is that of the generation that was expanded")

	// The same spec expanded again: nothing a client shows has changed.
	again := expand(t, "")
	assert.Equal(t, settled.SummaryRevision, again.SummaryRevision)
	_, summaryChanged = summarise(t, db, "p", `{"resources":0}`)
	assert.False(t, summaryChanged, "the same summary of the same generation is no revision")
	assert.Nil(t, since(settled.SummaryRevision))

	// The spec changes in a way that selects nothing else: only the interval differs.
	changed := put(`{"component":"example.org/app","rescan_interval":"48h"}`)
	assert.EqualValues(t, 2, changed.Generation)
	assert.EqualValues(t, 1, changed.ExpandedGeneration, "the summary is still that of the spec before")
	assert.EqualValues(t, 1, changed.SummaryGeneration)
	assert.Nil(t, since(settled.SummaryRevision), "a put alone is no revision")

	// A summariser that claimed the summary before the expansion of the new spec ended
	// saves the summary of what it may have read: the generation before.
	db.Exec(t, `
		INSERT INTO summary_marks AS m (policy_id, dirty_seq, dirty_at) VALUES ('p', nextval('summary_mark_seq'), now() - interval '1 year')
		ON CONFLICT (policy_id) DO UPDATE SET dirty_seq = nextval('summary_mark_seq'), dirty_at = EXCLUDED.dirty_at, claimed_until = NULL`)
	early, err := db.Store.ClaimDirty(ctx, 0, 1, lease)
	require.NoError(t, err)
	require.Len(t, early, 1)

	expanded := expand(t, "")
	assert.EqualValues(t, 2, expanded.ExpandedGeneration)
	assert.EqualValues(t, 1, expanded.SummaryGeneration, "expanded, and the summary still counts the selection before")
	woken := since(settled.SummaryRevision)
	require.NotNil(t, woken, "the finished expansion of a new generation is a new revision")
	assert.Equal(t, woken.Generation, woken.ExpandedGeneration)
	assert.Greater(t, woken.SummaryRevision, settled.SummaryRevision)

	// The early summariser read what it saves before the expansion as well: the digest
	// of the resources is the one the policy has.
	storedDigest := storetest.Value[[]byte](t, db, `SELECT summary_resources FROM scan_policies WHERE id = 'p'`)
	_, summaryChanged, err = db.Store.SaveSummary(ctx, "p", jsontext.Value(`{"resources":0}`), storedDigest, early[0].Seq)
	require.NoError(t, err)
	assert.False(t, summaryChanged, "the early summary is the one that is stored, for the generation that is stored")
	behind, err := db.Store.GetPolicy(ctx, "p")
	require.NoError(t, err)
	assert.EqualValues(t, 1, behind.SummaryGeneration, "it was claimed before the new spec was expanded: it does not vouch for it")
	assert.NotNil(t, behind.SummaryDirtyAt, "and the expansion marked the summary again")

	// The summary that is computed afterwards is the same as before, and it is the
	// summary of the new generation: that is a revision of its own, which is how a
	// client that follows revisions learns that the counts are those of the new spec.
	_, summaryChanged = summarise(t, db, "p", `{"resources":0}`)
	assert.True(t, summaryChanged)
	summarised := since(woken.SummaryRevision)
	require.NotNil(t, summarised, "the summary of a new generation is a new revision")
	assert.EqualValues(t, 2, summarised.SummaryGeneration)
	assert.JSONEq(t, `{"resources":0}`, string(summarised.Summary))
	woken = summarised

	// An expansion that fails finished as well: the error is that of the new spec.
	put(`{"component":"example.org/app","rescan_interval":"72h"}`)
	failed := expand(t, "registry unreachable")
	assert.EqualValues(t, 3, failed.ExpandedGeneration)
	assert.Equal(t, "registry unreachable", failed.LastError)
	assert.Greater(t, failed.SummaryRevision, woken.SummaryRevision)

	// An expansion of an outdated spec that finishes says which spec it used.
	db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '1 minute' WHERE id = 'p'`)
	stale, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
	require.NoError(t, err)
	put(`{"component":"example.org/app","rescan_interval":"96h"}`)
	require.NoError(t, db.Store.FinishExpansion(ctx, "p", stale.Generation, 0, db.Now(t).Add(time.Hour), ""))
	outdated, err := db.Store.GetPolicy(ctx, "p")
	require.NoError(t, err)
	assert.EqualValues(t, 4, outdated.Generation)
	assert.EqualValues(t, 3, outdated.ExpandedGeneration, "not the generation the policy has by now")

	listed, _, err := db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: store.AllTenants()}, store.Page{})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.EqualValues(t, 3, listed[0].ExpandedGeneration, "lists return it as well")
}

func Test_Integration_PolicyOriginClusterUID(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	in := store.PolicyInput{
		ID: "prod.team-a.app", Tenant: "prod/team-a", Spec: jsontext.Value(`{"component":"example.org/app"}`),
		Origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app", ClusterUID: "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11"},
	}
	created, changed, err := db.Store.PutPolicy(ctx, in)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, in.Origin, created.Origin)
	assert.JSONEq(t, `{"cluster":"prod","namespace":"team-a","name":"app","cluster_uid":"0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11"}`,
		storetest.Value[string](t, db, `SELECT origin::text FROM scan_policies WHERE id = $1`, in.ID), "it is a member of the stored origin")

	stored, err := db.Store.GetPolicy(ctx, in.ID)
	require.NoError(t, err)
	assert.Equal(t, in.Origin.ClusterUID, stored.Origin.ClusterUID)
	_, changed, err = db.Store.PutPolicy(ctx, in)
	require.NoError(t, err)
	assert.False(t, changed, "the same origin is no change")

	// A policy that is stored with the uid of one cluster is not taken over by another.
	other := in
	other.Origin.ClusterUID = "5f0c0a52-6a1b-4f43-8a52-0f1a3c1d9e77"
	other.Spec = jsontext.Value(`{"component":"example.org/taken"}`)
	_, _, err = db.Store.PutPolicy(ctx, other)
	require.ErrorIs(t, err, store.ErrClusterConflict)
	other.Spec = in.Spec
	_, _, err = db.Store.PutPolicy(ctx, other)
	require.ErrorIs(t, err, store.ErrClusterConflict, "also when it would change nothing else")
	kept, err := db.Store.GetPolicy(ctx, in.ID)
	require.NoError(t, err)
	assert.Equal(t, in.Origin, kept.Origin)
	assert.EqualValues(t, 1, kept.Generation, "nothing was written")
	assert.JSONEq(t, string(in.Spec), string(kept.Spec))

	// The error leaves a transaction usable.
	require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
		if _, _, err := tx.PutPolicy(ctx, other); !errors.Is(err, store.ErrClusterConflict) {
			return fmt.Errorf("want the conflict, got %w", err)
		}
		_, err := tx.GetPolicy(ctx, in.ID)
		return err
	}))

	// A put with the origin and without a uid keeps the stored one, and changes what
	// else it says.
	unnamed := in
	unnamed.Origin.ClusterUID = ""
	same, changed, err := db.Store.PutPolicy(ctx, unnamed)
	require.NoError(t, err)
	assert.False(t, changed, "the origin with the stored uid is the origin that is stored")
	assert.Equal(t, in.Origin.ClusterUID, same.Origin.ClusterUID)
	unnamed.Spec = jsontext.Value(`{"component":"example.org/app","suspend":true}`)
	replaced, changed, err := db.Store.PutPolicy(ctx, unnamed)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, in.Origin, replaced.Origin, "the uid is kept")
	assert.EqualValues(t, 2, replaced.Generation)

	// A policy that is stored without one takes the uid of the first put that names one.
	claimed, changed, err := db.Store.PutPolicy(ctx, store.PolicyInput{
		ID: "prod.team-a.late", Tenant: "prod/team-a", Spec: in.Spec, Origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "late"},
	})
	require.NoError(t, err)
	require.True(t, changed)
	assert.Empty(t, claimed.Origin.ClusterUID)
	claimed, changed, err = db.Store.PutPolicy(ctx, store.PolicyInput{
		ID: "prod.team-a.late", Tenant: "prod/team-a", Spec: in.Spec,
		Origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "late", ClusterUID: other.Origin.ClusterUID},
	})
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, other.Origin.ClusterUID, claimed.Origin.ClusterUID)

	// A policy without one has none, and its origin is stored as before.
	plain, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{
		ID: "prod.team-a.old", Tenant: "prod/team-a", Spec: in.Spec, Origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "old"},
	})
	require.NoError(t, err)
	assert.Empty(t, plain.Origin.ClusterUID)
	assert.JSONEq(t, `{"cluster":"prod","namespace":"team-a","name":"old"}`,
		storetest.Value[string](t, db, `SELECT origin::text FROM scan_policies WHERE id = 'prod.team-a.old'`))
	reports, _, err := db.Store.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: store.AllTenants(), OriginCluster: "prod"}, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, reports)
}

// Test_Integration_PolicyFirstPutsOfTwoClusters pins that two clusters that are
// configured with the same cluster id and put the same policy for the first time at the
// same moment do not both get it: one creates it, the other is told that the id is
// another cluster's, whichever of them is committed first.
func Test_Integration_PolicyFirstPutsOfTwoClusters(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	const rounds, clusters = 20, 4

	for round := range rounds {
		id := fmt.Sprintf("prod.team-a.app-%d", round)
		type outcome struct {
			uid     string
			changed bool
			err     error
		}
		outcomes := make(chan outcome, clusters)
		start := make(chan struct{})
		for cluster := range clusters {
			uid := fmt.Sprintf("uid-%d", cluster)
			go func() {
				<-start
				var changed bool
				// In a transaction of the caller, as the service puts.
				err := db.Store.InTx(ctx, func(tx *store.Tx) error {
					var err error
					_, changed, err = tx.PutPolicy(ctx, store.PolicyInput{
						ID: id, Tenant: "prod/team-a", Spec: jsontext.Value(`{"component":"example.org/app"}`),
						Origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: fmt.Sprintf("app-%d", round), ClusterUID: uid},
					})
					return err
				})
				outcomes <- outcome{uid: uid, changed: changed, err: err}
			}()
		}
		close(start)

		winner := ""
		for range clusters {
			got := <-outcomes
			if got.err != nil {
				require.ErrorIs(t, got.err, store.ErrClusterConflict, "round %d", round)
				continue
			}
			require.Empty(t, winner, "round %d: two clusters were given the policy", round)
			require.True(t, got.changed)
			winner = got.uid
		}
		require.NotEmpty(t, winner, "round %d: one cluster creates the policy", round)
		stored, err := db.Store.GetPolicy(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, winner, stored.Origin.ClusterUID)
		assert.EqualValues(t, 1, stored.Generation, "the policy was written once")
	}
}
