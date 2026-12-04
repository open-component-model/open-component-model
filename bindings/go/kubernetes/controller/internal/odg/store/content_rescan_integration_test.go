package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// license is a scanner that reads the SBOMs of another one.
const license = "license"

// inventory is a CycloneDX document with the given components.
func inventory(components ...string) scan.SBOM {
	listed := make([]string, len(components))
	for i, name := range components {
		listed[i] = `{"type":"library","name":"` + name + `","version":"1.0.0"}`
	}
	return scan.SBOM{
		Format:   scan.SBOMFormatCycloneDX,
		Document: []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","components":[` + strings.Join(listed, ",") + `]}`),
	}
}

// contentReport is the report of a scan of content that took the given inventory and
// found nothing.
func contentReport(sbom scan.SBOM) *scan.Report {
	report := reportOf(scan.PlatformResult{SBOM: &sbom})
	report.Target = scan.TargetKindFile
	return report
}

// contentVersion returns the version of the scanner that was asked about the content of
// the artifact, nil when none was.
func contentVersion(t *testing.T, db *storetest.DB, artifactID int64, scanner string) *string {
	t.Helper()
	states, err := db.Store.ArtifactScans(t.Context(), []int64{artifactID})
	require.NoError(t, err)
	for i := range states {
		if states[i].Scanner == scanner {
			return states[i].ContentVersion
		}
	}
	return nil
}

// Test_Integration_InventorySize pins what the store says about the size of an
// inventory: it is counted when the document is stored and read from beside it, a
// document that was stored without its count is counted when it is read, and a document
// that is stored already is not written again.
func Test_Integration_InventorySize(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	id := artifact(t, db, 1)
	sizes := func() map[string]*int {
		t.Helper()
		parts, err := db.Store.SBOMParts(ctx, id, trivy)
		require.NoError(t, err)
		sizes := map[string]*int{}
		for _, part := range parts {
			sizes[part.Platform] = part.Components
		}
		return sizes
	}

	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, amd64, inventory("openssl", "zlib")))
	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, arm64, inventory()))
	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, "linux/s390x", scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`[]`)}))
	require.NoError(t, db.Store.PutSBOM(ctx, id, store.SourceOCM, "", scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(`{"spdxVersion":"SPDX-2.3","packages":[{"name":"x"}]}`)}))

	read := sizes()
	require.NotNil(t, read[amd64])
	assert.Equal(t, 2, *read[amd64])
	require.NotNil(t, read[arm64], "an inventory of nothing is counted: zero is not unknown")
	assert.Zero(t, *read[arm64])
	assert.Nil(t, read["linux/s390x"], "a document that cannot be read as an inventory has no count")
	assert.Equal(t, 2, count(t, db, `SELECT components FROM artifact_sboms WHERE source = 'trivy' AND platform = $1`, amd64),
		"the count is stored beside the document")
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM artifact_sboms WHERE components IS NULL`), "what is not counted has none")

	t.Run("a document that was stored without its count is counted when it is read", func(t *testing.T) {
		db.Exec(t, `UPDATE artifact_sboms SET components = NULL WHERE source = 'trivy'`)
		read := sizes()
		require.NotNil(t, read[amd64])
		assert.Equal(t, 2, *read[amd64])
		require.NotNil(t, read[arm64])
		assert.Zero(t, *read[arm64])
	})

	t.Run("a document that is stored is not written again, another one replaces it", func(t *testing.T) {
		db.Exec(t, `UPDATE artifact_sboms SET components = 2 WHERE source = 'trivy' AND platform = $1`, amd64)
		before := written(t, db, "artifact_sboms")
		require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, amd64, inventory("openssl", "zlib")))
		assert.Equal(t, before, written(t, db, "artifact_sboms"))

		require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, amd64, inventory("openssl", "zlib", "curl")))
		assert.NotEqual(t, before, written(t, db, "artifact_sboms"))
		read := sizes()
		require.NotNil(t, read[amd64])
		assert.Equal(t, 3, *read[amd64], "the count is that of the document that is stored now")
		assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM artifact_sboms`), "one document per source and platform")
	})
}

// Test_Integration_ContentVersion pins which scans record the version of the scanner as
// the one that was asked about the content of an artifact: a scan of content that
// ended with a report or was skipped, with the version the scanner declares.
func Test_Integration_ContentVersion(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	id := artifact(t, db, 1)
	commitAs := func(kind store.ScanKind, declared string, report *scan.Report) {
		t.Helper()
		_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: id, Scanner: trivy, ScannerVersion: declared, Kind: kind, Cause: store.CauseRematch, Report: report,
		})
		require.NoError(t, err)
	}
	record := func(kind store.ScanKind, status, declared string) {
		t.Helper()
		_, err := db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: id, Scanner: trivy, ScannerVersion: declared, Kind: kind, Status: status})
		require.NoError(t, err)
	}

	record(store.ScanKindContent, store.ScanFailed, "1.0.0")
	assert.Nil(t, contentVersion(t, db, id, trivy), "a scan that failed has not been through the content: its task is tried again")

	// The report names another version than the scanner declares: what is recorded as
	// the version of the content scan is what the scanner declares, which is what the
	// state is compared with.
	report := contentReport(inventory())
	report.ScannerVersion = "0.76.2"
	commitAs(store.ScanKindContent, "1.0.0", report)
	asked := contentVersion(t, db, id, trivy)
	require.NotNil(t, asked)
	assert.Equal(t, "1.0.0", *asked)
	assert.Equal(t, "0.76.2", storetest.Value[string](t, db, `SELECT last_scanner_version FROM artifact_scans WHERE scanner = 'trivy'`),
		"the version of the scan is the one its report names")

	for name, other := range map[string]func(){
		"a match":            func() { commitAs(store.ScanKindMatch, "2.0.0", reportOf(result(""))) },
		"a pushed report":    func() { commitAs(store.ScanKindPush, "2.0.0", reportOf(result(""))) },
		"a match that fails": func() { record(store.ScanKindMatch, store.ScanFailed, "2.0.0") },
		"a match skipped":    func() { record(store.ScanKindMatch, store.ScanSkipped, "2.0.0") },
		"a content failure":  func() { record(store.ScanKindContent, store.ScanFailed, "2.0.0") },
	} {
		other()
		asked := contentVersion(t, db, id, trivy)
		require.NotNil(t, asked, name)
		assert.Equal(t, "1.0.0", *asked, "%s says nothing about who scanned the content", name)
	}

	record(store.ScanKindContent, store.ScanSkipped, "2.0.0")
	asked = contentVersion(t, db, id, trivy)
	require.NotNil(t, asked)
	assert.Equal(t, "2.0.0", *asked, "a scanner that turns the content down was asked about it")

	// A scanner that declares no version is recorded with none, which is not "never".
	commitAs(store.ScanKindContent, "", contentReport(inventory()))
	asked = contentVersion(t, db, id, trivy)
	require.NotNil(t, asked)
	assert.Empty(t, *asked)
}

// Test_Integration_Readers pins who is asked again when a commit stores another
// inventory than the one that was there: the scanners that read it and have to do with
// the artifact, in the transaction of the commit, and nobody when the inventory is the
// one that is stored.
func Test_Integration_Readers(t *testing.T) {
	t.Parallel()
	readers := func(artifactID int64, scanners ...string) []store.NewTask {
		tasks := make([]store.NewTask, len(scanners))
		for i, scanner := range scanners {
			tasks[i] = store.NewTask{
				Kind: store.TaskMatch, Scanner: scanner, ArtifactID: artifactID, Priority: store.PriorityCritical, Cause: store.CauseTrigger,
				Traceparent: "00-11111111111111111111111111111111-2222222222222222-01",
			}
		}
		return tasks
	}
	// content commits the report of a content task of trivy that a worker holds.
	content := func(t *testing.T, db *storetest.DB, artifactID int64, sbom scan.SBOM, asked ...string) store.CommitScanResult {
		t.Helper()
		enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: artifactID, Priority: store.PriorityCritical, Cause: store.CauseTrigger})
		held := claim(t, db, "w")
		require.Equal(t, store.TaskContent, held.Kind)
		res, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, ScannerVersion: "0.76.2", Kind: store.ScanKindContent, Cause: held.Cause,
			Report: contentReport(sbom), Task: &store.TaskLease{ID: held.ID, Owner: "w"}, Readers: readers(artifactID, asked...),
		})
		require.NoError(t, err)
		return res
	}
	tasksOf := func(t *testing.T, db *storetest.DB) map[string]store.Task {
		t.Helper()
		listed, _, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		byScanner := map[string]store.Task{}
		for _, listed := range listed {
			byScanner[listed.Scanner] = listed
		}
		return byScanner
	}

	t.Run("the scanners that read the inventory are asked when it is replaced, and only those that scanned the artifact", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		id := artifact(t, db, 1)

		// The first inventory: nobody has read one yet, so nobody is asked again. (The
		// tasks of the scanners that wait for it are in the queue, and are woken.)
		first := content(t, db, id, inventory(), "aaa-reader", license, "zzz-reader")
		assert.Equal(t, 1, first.SBOMsStored)
		assert.Empty(t, first.ReadersAsked)
		assert.Empty(t, tasksOf(t, db))

		// Two of the readers scanned the artifact from that inventory; the third was
		// never asked about it. One sorts before the scanner of the commit, one after.
		commit(t, db, id, "aaa-reader", reportOf(result("")))
		commit(t, db, id, "zzz-reader", reportOf(result("")))

		same := content(t, db, id, inventory(), "aaa-reader", license, "zzz-reader")
		assert.Zero(t, same.SBOMsStored, "the inventory that is stored is not stored again")
		assert.Empty(t, same.ReadersAsked)
		assert.Empty(t, tasksOf(t, db), "and nobody has anything new to read")

		healed := content(t, db, id, inventory("stdlib", "example.org/mod"), "zzz-reader", license, "aaa-reader")
		assert.Equal(t, 1, healed.SBOMsStored)
		assert.Equal(t, []string{"aaa-reader", "zzz-reader"}, healed.ReadersAsked, "in the order of the queue, without the scanner that never scanned it")
		queued := tasksOf(t, db)
		require.Len(t, queued, 2, "the task of the commit is ended, the readers have theirs")
		for _, scanner := range []string{"aaa-reader", "zzz-reader"} {
			asked := queued[scanner]
			assert.Equal(t, store.TaskMatch, asked.Kind, scanner)
			assert.Equal(t, store.TaskPending, asked.State, scanner)
			assert.Equal(t, store.PriorityCritical, asked.Priority, scanner)
			assert.Equal(t, store.CauseTrigger, asked.Cause, scanner)
			assert.NotEmpty(t, asked.Traceparent, scanner)
		}
	})

	t.Run("a reader that a worker has reads once more when the inventory is replaced, and not when it is the first", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		id := artifact(t, db, 1)

		// The reader has its first task for the artifact, and a worker has it: it has no
		// scan state yet. It found no inventory, and is about to be put off until the
		// scan that takes one has ended: it reads that inventory then, and is not asked
		// to run once more for it.
		enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: license, ArtifactID: id, Cause: store.CauseExpansion})
		reading, err := db.Store.Claim(t.Context(), license, "reader", lease, false)
		require.NoError(t, err)
		require.NotNil(t, reading)
		first := content(t, db, id, inventory(), license)
		assert.Equal(t, 1, first.SBOMsStored)
		assert.Empty(t, first.ReadersAsked)
		assert.False(t, task(t, db, reading.ID).Rerun)

		// Still without scan state, and still running: what it is given now is the
		// inventory of before, which this commit replaces.
		res := content(t, db, id, inventory("stdlib"), license)
		assert.Equal(t, []string{license}, res.ReadersAsked)
		running := task(t, db, reading.ID)
		assert.Equal(t, store.TaskRunning, running.State)
		assert.True(t, running.Rerun, "its work in progress does not satisfy the request")

		require.NoError(t, db.Store.FinishTask(t.Context(), reading.ID, reading.Kind))
		again := task(t, db, reading.ID)
		assert.Equal(t, store.TaskPending, again.State)
		assert.Equal(t, store.TaskMatch, again.Kind)

		// A task that waits in the queue reads what is stored when it runs: nothing to ask.
		queued := content(t, db, id, inventory("stdlib", "zlib"), license)
		assert.Equal(t, 1, queued.SBOMsStored)
		assert.Empty(t, queued.ReadersAsked)
		assert.False(t, task(t, db, reading.ID).Rerun)
	})

	t.Run("a pushed report asks its readers as well, and tasks that are no readers are refused", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		id := artifact(t, db, 1)
		other := artifact(t, db, 2)
		commit(t, db, id, license, reportOf(result("")))

		pushed := func(asked []store.NewTask) (store.CommitScanResult, error) {
			return db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: id, Scanner: trivy, Kind: store.ScanKindPush, Report: contentReport(inventory("stdlib")), Readers: asked,
			})
		}
		for name, wrong := range map[string]store.NewTask{
			"a content task":             {Kind: store.TaskContent, Scanner: license, ArtifactID: id, Priority: store.PriorityLow},
			"the scanner of the scan":    {Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Priority: store.PriorityLow},
			"a task without scanner":     {Kind: store.TaskMatch, ArtifactID: id, Priority: store.PriorityLow},
			"a task of another artifact": {Kind: store.TaskMatch, Scanner: license, ArtifactID: other, Priority: store.PriorityLow},
		} {
			_, err := pushed([]store.NewTask{wrong})
			require.ErrorContains(t, err, "reads the sboms", name)
		}
		assert.Zero(t, count(t, db, `SELECT count(*) FROM artifact_sboms`), "a commit that is refused stores nothing")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks`))

		res, err := pushed(readers(id, license))
		require.NoError(t, err)
		assert.Equal(t, []string{license}, res.ReadersAsked)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'license' AND kind = 'match' AND state = 'pending'`))
	})
}

// Test_Integration_ContentAskedOfRunningMatch pins what becomes of a match task that
// content is asked for while a worker has it: the task is a content task from then on,
// the work in progress is still the match it was, and when that ends the task runs once
// more, as content.
func Test_Integration_ContentAskedOfRunningMatch(t *testing.T) {
	t.Parallel()
	// matching returns a match task of trivy that a worker has, and that content was
	// asked for after the worker got it.
	matching := func(t *testing.T, db *storetest.DB) (held, asked *store.Task) {
		t.Helper()
		id := artifact(t, db, 1)
		enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Priority: store.PriorityLow, Cause: store.CauseRematch})
		held = claim(t, db, "w")
		require.Equal(t, store.TaskMatch, held.Kind)
		asked = enqueue(t, db, store.NewTask{
			Kind: store.TaskContent, Scanner: trivy, ArtifactID: id, Mode: scan.ModeSBOMWithBinaryFallback,
			Priority: store.PriorityCritical, Cause: store.CauseTrigger,
		})
		return held, asked
	}

	t.Run("the request is merged into the task a worker has", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		held, asked := matching(t, db)
		assert.Equal(t, held.ID, asked.ID, "there is one task per scanner and artifact")
		assert.Equal(t, store.TaskContent, asked.Kind)
		assert.Equal(t, store.TaskRunning, asked.State)
		assert.Equal(t, store.PriorityCritical, asked.Priority)
		assert.Equal(t, scan.ModeSBOMWithBinaryFallback, asked.Mode, "with the mode of the request for the content")
		assert.False(t, asked.Rerun)
	})

	t.Run("the commit of the match leaves the task to be run as content", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		held, _ := matching(t, db)
		_, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
			ArtifactID: *held.ArtifactID, Scanner: trivy, Kind: store.ScanKind(held.Kind), Cause: held.Cause, Report: reportOf(result("")),
			Task: &store.TaskLease{ID: held.ID, Owner: "w"},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans WHERE kind = 'match'`), "what was committed is what was scanned")
		assert.Nil(t, contentVersion(t, db, *held.ArtifactID, trivy))

		left := task(t, db, held.ID)
		assert.Equal(t, store.TaskPending, left.State)
		assert.Equal(t, store.TaskContent, left.Kind)
		assert.Zero(t, left.Attempts)
		assert.Empty(t, left.LeaseOwner)

		// The content scan ends the task.
		content := claim(t, db, "w")
		require.Equal(t, store.TaskContent, content.Kind)
		_, err = db.Store.CommitScan(t.Context(), store.CommitScanParams{
			ArtifactID: *held.ArtifactID, Scanner: trivy, ScannerVersion: "0.76.2", Kind: store.ScanKind(content.Kind), Cause: content.Cause,
			Report: contentReport(inventory("stdlib")), Task: &store.TaskLease{ID: content.ID, Owner: "w"},
		})
		require.NoError(t, err)
		_, err = db.Store.GetTask(t.Context(), held.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("so does a match that ends without a report", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		held, _ := matching(t, db)
		require.NoError(t, db.Store.FinishTask(t.Context(), held.ID, held.Kind))
		left := task(t, db, held.ID)
		assert.Equal(t, store.TaskPending, left.State)
		assert.Equal(t, store.TaskContent, left.Kind)

		// The content task that follows is done when it ends.
		claim(t, db, "w")
		require.NoError(t, db.Store.FinishTask(t.Context(), held.ID, store.TaskContent))
		_, err := db.Store.GetTask(t.Context(), held.ID)
		require.ErrorIs(t, err, store.ErrNotFound, "the content task that ran is done")
	})

	t.Run("a content task that is asked for again while it runs matches afterwards, as before", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		queued := contentTask(t, db, 1, store.PriorityHigh)
		held := claim(t, db, "w")
		// Content is asked for while the content is being scanned: the scan in progress
		// satisfies it.
		again := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *queued.ArtifactID, Priority: store.PriorityCritical, Cause: store.CauseTrigger})
		assert.False(t, again.Rerun)
		require.NoError(t, db.Store.FinishTask(t.Context(), held.ID, held.Kind))
		_, err := db.Store.GetTask(t.Context(), held.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}
