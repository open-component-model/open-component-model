package scanpolicy

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// errAway is what a kube-apiserver answers for an API whose server it cannot reach.
var errAway = apierrors.NewServiceUnavailable("the server is currently unable to handle the request")

// errNoResource is what a kube-apiserver answers for a resource it does not serve: not
// found, and no object named.
var errNoResource = apierrors.NewNotFound(schema.GroupResource{Group: "openreports.io", Resource: "reports"}, "")

// stubDiscovery answers whether the cluster serves the OpenReports API.
type stubDiscovery struct {
	discovery.ServerResourcesInterface
	served *atomic.Bool
	asked  *atomic.Int64
}

func (d stubDiscovery) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	d.asked.Add(1)
	if !d.served.Load() {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, "")
	}
	return &metav1.APIResourceList{
		GroupVersion: groupVersion,
		APIResources: []metav1.APIResource{{Name: "reports", Namespaced: true}, {Name: "clusterreports"}},
	}, nil
}

// reportsFixture is a Reports over a fake cluster and the fake service, with what a
// test changes of them.
type reportsFixture struct {
	reports *Reports
	service *fakeService
	// cluster holds the ScanPolicy objects and the reports.
	cluster client.Client
	// calls counts the requests for reports and makes them fail.
	calls *clusterCalls
	// served is what discovery answers; asked counts its answers.
	served *atomic.Bool
	asked  *atomic.Int64
}

func newReportsFixture(t *testing.T, objects ...client.Object) *reportsFixture {
	t.Helper()
	service, api, stop, err := newFakeService()
	require.NoError(t, err)
	t.Cleanup(stop)

	scheme := testScheme(t)
	require.NoError(t, openreportsv1alpha1.Install(scheme))
	f := &reportsFixture{
		service: service,
		cluster: clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		calls:   &clusterCalls{},
		served:  &atomic.Bool{},
		asked:   &atomic.Int64{},
	}
	f.served.Store(true)
	f.reports, err = NewReports(ReportsOptions{
		API:    api,
		Reader: countingReader{Reader: f.cluster, calls: f.calls},
		// The fake cluster gives an object no UID; a cluster does.
		Writer:  countingWriter{Writer: identifyingWriter{Writer: f.cluster, created: &atomic.Int64{}}, calls: f.calls},
		Objects: f.cluster,
		Discovery: failingDiscovery{
			ServerResourcesInterface: stubDiscovery{served: f.served, asked: f.asked},
			calls:                    f.calls,
		},
		MaxResultsPerReport: testMaxResults,
	})
	require.NoError(t, err)
	return f
}

// identifyingWriter gives every object it creates a UID of its own, as a cluster does.
type identifyingWriter struct {
	client.Writer
	created *atomic.Int64
}

func (w identifyingWriter) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	obj.SetUID(types.UID("created-" + strconv.FormatInt(w.created.Add(1), 10)))
	return w.Writer.Create(ctx, obj, opts...)
}

// tick runs what the poller runs after a poll and returns the objects it woke.
func (f *reportsFixture) tick(t *testing.T) []string {
	t.Helper()
	var woken []string
	f.reports.tick(t.Context(), func(_ context.Context, key client.ObjectKey) error {
		woken = append(woken, key.String())
		return nil
	})
	return woken
}

func scanPolicyObject(namespace, name string) *v1alpha1.ScanPolicy {
	return &v1alpha1.ScanPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + name)}}
}

// testScope is the UID of the object the ScanPolicy objects of the tests refer to.
const testScope = types.UID("uid-of-the-component")

// recordingWriter notes every write of a report, in order, as "<verb> <name>", and
// fails the write that is named.
type recordingWriter struct {
	client.Writer
	writes *[]string
	// failing is the write that fails, as it is noted.
	failing *string
}

func (w recordingWriter) note(verb string, obj client.Object) error {
	write := verb + " " + obj.GetName()
	*w.writes = append(*w.writes, write)
	if write == *w.failing {
		return errors.New("the write failed")
	}
	return nil
}

func (w recordingWriter) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := w.note("create", obj); err != nil {
		return err
	}
	return w.Writer.Create(ctx, obj, opts...)
}

func (w recordingWriter) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := w.note("update", obj); err != nil {
		return err
	}
	return w.Writer.Update(ctx, obj, opts...)
}

func (w recordingWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := w.note("mark", obj); err != nil {
		return err
	}
	return w.Writer.Patch(ctx, obj, patch, opts...)
}

func (w recordingWriter) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := w.note("delete", obj); err != nil {
		return err
	}
	return w.Writer.Delete(ctx, obj, opts...)
}

func TestNewReports(t *testing.T) {
	f := newReportsFixture(t)
	valid := ReportsOptions{
		API: f.reports.api, Reader: f.cluster, Writer: f.cluster, Objects: f.cluster,
		Discovery: stubDiscovery{}, MaxResultsPerReport: 1,
	}
	_, err := NewReports(valid)
	require.NoError(t, err)

	for name, change := range map[string]func(o *ReportsOptions){
		"client of the Open Delivery Gear service": func(o *ReportsOptions) { o.API = nil },
		"a reader and a writer":                    func(o *ReportsOptions) { o.Writer = nil },
		"discovery client":                         func(o *ReportsOptions) { o.Discovery = nil },
		"invalid number of results per report 0":   func(o *ReportsOptions) { o.MaxResultsPerReport = 0 },
	} {
		options := valid
		change(&options)
		_, err := NewReports(options)
		require.ErrorContains(t, err, name)
	}
}

// What decides whether the findings of a resource are read: the revision its reports
// are marked with against the revision the service reports the resource with now, and
// the object they name as their scope against the one the ScanPolicy refers to now.
func TestResourceChanged(t *testing.T) {
	// marked is chunk 0 of a resource as a publication leaves it: marked with the
	// revision and with the number of reports of the resource, 0 for no number, and
	// naming the UID of its scope, "" for none.
	scoped := func(revision string, reports int, scope types.UID) *chunkMeta {
		meta := &chunkMeta{}
		marks := map[string]string{annotationRevision: revision}
		if reports > 0 {
			marks[annotationReports] = strconv.Itoa(reports)
		}
		if scope != "" {
			marks[annotationScope] = string(scope)
		}
		meta.SetAnnotations(marks)
		return meta
	}
	marked := func(revision string, reports int) *chunkMeta { return scoped(revision, reports, testScope) }

	tests := []struct {
		name     string
		chunks   map[int]*chunkMeta
		revision string
		want     bool
	}{
		{"published for the revision it has now", map[int]*chunkMeta{0: marked("4f0c", 1)}, "4f0c", false},
		{"published for the revision it has now, in three reports", map[int]*chunkMeta{0: marked("4f0c", 3), 1: {}, 4: {}}, "4f0c", false},
		{"published for another revision", map[int]*chunkMeta{0: marked("3a9e", 1)}, "4f0c", true},
		{"a revision is compared, not ordered", map[int]*chunkMeta{0: marked("5", 1)}, "4", true},
		{"the mark is that of chunk 0", map[int]*chunkMeta{0: marked("3a9e", 2), 1: marked("4f0c", 2)}, "4f0c", true},
		{"reports without a mark", map[int]*chunkMeta{0: {}}, "4f0c", true},
		{"no reports in the cluster", nil, "4f0c", true},
		{"chunk 0 is gone", map[int]*chunkMeta{1: marked("4f0c", 2)}, "4f0c", true},
		{"a chunk beyond chunk 0 is gone", map[int]*chunkMeta{0: marked("4f0c", 3), 2: {}}, "4f0c", true},
		{"a report too many", map[int]*chunkMeta{0: marked("4f0c", 1), 1: {}}, "4f0c", true},
		{"reports that do not say how many they are", map[int]*chunkMeta{0: marked("4f0c", 0)}, "4f0c", true},
		{"a service that tells no revision, and reports without a mark", map[int]*chunkMeta{0: {}}, "", true},
		{"a service that tells no revision, and reports marked with none", map[int]*chunkMeta{0: marked("", 1)}, "", true},
		{"published for another object of the name of its scope", map[int]*chunkMeta{0: scoped("4f0c", 1, "uid-of-the-one-before")}, "4f0c", true},
		{"published before reports named the UID of their scope", map[int]*chunkMeta{0: scoped("4f0c", 1, "")}, "4f0c", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report := resourceReport(testTenant, 7, "image", "trivy")
			report.Revision = tc.revision
			require.Equal(t, tc.want, resourceChanged(&report, tc.chunks, testScope))
		})
	}
}

// The books of a publication: every resource is marked with the revision its reports
// were published for, and the next publication reads the findings of the resources
// that have another revision now, and of no others.
func TestPublishReadsTheFindingsOfChangedResourcesOnly(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	policy := scanPolicyObject("team-a", "app")
	f := newReportsFixture(t, policy)
	id := odgv2.PolicyID("kind", policy.Namespace, policy.Name)
	f.service.setReports(id, resourceReport(testTenant, 7, "image", "trivy"), resourceReport(testTenant, 8, "chart", "trivy"))
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4), vulnerability(testTenant, 2, "LOW", 1))
	f.service.setFindings(8, vulnerability(testTenant, 3, "MEDIUM", 2))

	// marks returns the revision every report is marked with, by its name.
	marks := func() map[string]string {
		t.Helper()
		list := &openreportsv1alpha1.ReportList{}
		r.NoError(f.cluster.List(ctx, list))
		out := make(map[string]string, len(list.Items))
		for _, report := range list.Items {
			out[report.Name] = report.Annotations[annotationRevision]
		}
		return out
	}
	// current returns the revision the service reports the resources with, by the name
	// of chunk 0 of each.
	current := func(resourceIDs ...int64) map[string]string {
		out := make(map[string]string, len(resourceIDs))
		for _, resourceID := range resourceIDs {
			out[reportName(policy.Name, resourceID, 0)] = f.service.revisionOf(resourceID)
		}
		return out
	}
	// queried returns the resources findings were asked for since it was called last.
	seen := 0
	queried := func() [][]int64 {
		all := f.service.queriedResources()
		defer func() { seen = len(all) }()
		return all[seen:]
	}
	// publish runs a publication and returns what it did and what it asked the cluster.
	publish := func(trusted bool) (published, calls) {
		t.Helper()
		before := f.calls.now()
		done, err := f.reports.publish(ctx, policy, id, testScope, trusted, nil)
		r.NoError(err)
		return done, f.calls.since(before)
	}

	// Nothing is known of the cluster: everything is read, written and marked.
	done, asked := publish(false)
	r.Equal(published{resources: 2, reports: 2, results: 3, written: 2}, done)
	r.Equal(calls{Lists: 1, Creates: 2}, asked, "the mark comes with the report: no write of its own")
	r.Equal(current(7, 8), marks())
	r.Equal([][]int64{{7, 8}}, queried())

	// Every resource has the revision its reports are marked with: no finding is read,
	// and the results are counted by what the reports say they hold.
	done, asked = publish(true)
	r.Equal(published{resources: 2, reports: 2, results: 3}, done)
	r.Equal(calls{Lists: 1}, asked)
	r.Empty(queried())

	// One resource has a new revision, and its results say the same: an assessment
	// changed that no result shows. It is read, the other is not. Its reports say what
	// they are to say, so that only the mark is written.
	f.service.touch(8)
	done, asked = publish(true)
	r.Equal(published{resources: 2, reports: 2, results: 3, marked: 1}, done)
	r.Equal(calls{Lists: 1, Marks: 1}, asked, "its reports are not even read: their digests add up")
	r.Equal([][]int64{{8}}, queried())
	r.Equal(current(7, 8), marks())

	// A resource the policy selects now has no reports: it is read, the others are not.
	f.service.setReports(id, resourceReport(testTenant, 7, "image", "trivy"), resourceReport(testTenant, 8, "chart", "trivy"),
		resourceReport(testTenant, 9, "sidecar", "trivy"))
	done, asked = publish(true)
	r.Equal(published{resources: 3, reports: 3, results: 3, written: 1}, done)
	r.Equal(calls{Lists: 1, Creates: 1}, asked)
	r.Equal([][]int64{{9}}, queried())

	// The findings of one resource changed: it has a new revision, is read and
	// written, with its mark. The others are neither read nor written, although the
	// summary of their policy has a new revision with it.
	before := marks()
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4))
	done, asked = publish(true)
	r.Equal(published{resources: 3, reports: 3, results: 2, written: 1}, done)
	r.Equal(calls{Lists: 1, Gets: 1, Updates: 1}, asked)
	r.Equal([][]int64{{7}}, queried())
	r.Equal(current(7, 8, 9), marks())
	r.NotEqual(before["app-7-0"], marks()["app-7-0"])

	// Reports that are not known to be those of a complete publication are compared
	// with what they are to say, whatever they are marked with.
	done, asked = publish(false)
	r.Equal(published{resources: 3, reports: 3, results: 2}, done)
	r.Equal(calls{Lists: 1}, asked)
	r.Equal([][]int64{{7, 8, 9}}, queried())

	// A report that does not say how many results it holds is none to count by.
	stale := &openreportsv1alpha1.Report{}
	r.NoError(f.cluster.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "app-8-0"}, stale))
	delete(stale.Annotations, annotationResults)
	r.NoError(f.cluster.Update(ctx, stale))
	done, _ = publish(true)
	r.Equal(published{resources: 3, reports: 3, results: 2, written: 1}, done)
	r.Equal([][]int64{{8}}, queried())
}

// The mark is what a later publication takes for "nothing to do". It is written with the
// last write for a resource, so that a publication that ends half way leaves none.
func TestPublishMarksAResourceLast(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	policy := scanPolicyObject("team-a", "app")
	f := newReportsFixture(t, policy)
	id := odgv2.PolicyID("kind", policy.Namespace, policy.Name)
	var (
		writes  []string
		failing string
	)
	f.reports.writer = recordingWriter{Writer: f.reports.writer, writes: &writes, failing: &failing}
	f.reports.limit = 2
	wrote := func() []string {
		defer func() { writes = nil }()
		return slices.Clone(writes)
	}

	findings := []odgv2.Finding{
		vulnerability(testTenant, 1, "HIGH", 4), vulnerability(testTenant, 2, "HIGH", 4), vulnerability(testTenant, 3, "HIGH", 4),
		vulnerability(testTenant, 4, "HIGH", 4), vulnerability(testTenant, 5, "HIGH", 4),
	}
	reported := resourceReport(testTenant, 7, "image", "trivy")
	f.service.setReports(id, reported)
	f.service.setFindings(7, findings...)

	// The publication ends before the last chunk is written: chunk 0, which would
	// carry the mark, is not there yet, and the resource counts as changed.
	failing = "create app-7-2"
	_, err := f.reports.publish(ctx, policy, id, testScope, false, nil)
	r.ErrorContains(err, "failed to create report app-7-2")
	r.Equal([]string{"create app-7-1", "create app-7-2"}, wrote())
	chunks, _, err := f.reports.existing(ctx, policy)
	r.NoError(err)
	reported.Revision = f.service.revisionOf(7)
	r.True(resourceChanged(&reported, chunks[7], testScope))

	failing = ""
	done, err := f.reports.publish(ctx, policy, id, testScope, true, nil)
	r.NoError(err)
	r.Equal(published{resources: 1, reports: 3, results: 5, written: 2}, done)
	r.Equal([]string{"create app-7-2", "create app-7-0"}, wrote())

	// A finding of the last chunk is gone, and with it the chunk: it is deleted before
	// chunk 0 is marked with the new revision.
	f.service.setFindings(7, findings[:4]...)
	done, err = f.reports.publish(ctx, policy, id, testScope, true, nil)
	r.NoError(err)
	r.Equal(published{resources: 1, reports: 2, results: 4, deleted: 1, marked: 1}, done)
	r.Equal([]string{"delete app-7-2", "mark app-7-0"}, wrote())

	// A mark that could not be written leaves the old one: the resource is read again.
	was := f.service.revisionOf(7)
	f.service.touch(7)
	failing = "mark app-7-0"
	_, err = f.reports.publish(ctx, policy, id, testScope, true, nil)
	r.ErrorContains(err, "failed to mark report app-7-0 with the revision it is published for")
	chunks, _, err = f.reports.existing(ctx, policy)
	r.NoError(err)
	r.Equal(was, chunks[7][0].GetAnnotations()[annotationRevision])
	r.Equal("2", chunks[7][0].GetAnnotations()[annotationReports], "chunk 0 names the reports of its resource")
	reported.Revision = f.service.revisionOf(7)
	r.True(resourceChanged(&reported, chunks[7], testScope))
}

// Reports that are gone are written again by a publication that trusts the marks, with
// the revision of their resource as it was: chunk 0 that is not there, and a chunk
// beyond it that chunk 0 counts. The caller is told before the first write, and only
// when there is one to make.
func TestPublishWritesTheReportsAgainThatAreGone(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	policy := scanPolicyObject("team-a", "app")
	f := newReportsFixture(t, policy)
	id := odgv2.PolicyID("kind", policy.Namespace, policy.Name)
	f.reports.limit = 2
	f.service.setReports(id, resourceReport(testTenant, 7, "image", "trivy"), resourceReport(testTenant, 8, "chart", "trivy"))
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4), vulnerability(testTenant, 2, "HIGH", 4), vulnerability(testTenant, 3, "HIGH", 4))
	f.service.setFindings(8, vulnerability(testTenant, 4, "LOW", 1))

	seen := 0
	queried := func() [][]int64 {
		all := f.service.queriedResources()
		defer func() { seen = len(all) }()
		return all[seen:]
	}
	// publish runs a publication that trusts the marks, and returns what it did, what
	// it asked the cluster, and how often it said that the reports differ, and when:
	// after how many writes.
	publish := func() (done published, asked calls, told []calls) {
		t.Helper()
		before := f.calls.now()
		done, err := f.reports.publish(ctx, policy, id, testScope, true, func(context.Context) error {
			told = append(told, f.calls.since(before))
			return nil
		})
		r.NoError(err)
		return done, f.calls.since(before), told
	}
	gone := func(name string) {
		t.Helper()
		r.NoError(f.cluster.Delete(ctx, &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{Namespace: policy.Namespace, Name: name}}))
	}

	done, asked, told := publish()
	r.Equal(published{resources: 2, reports: 3, results: 4, written: 3}, done)
	r.Equal(calls{Lists: 1, Creates: 3}, asked)
	r.Equal([]calls{{Lists: 1}}, told, "said once, after the reports were listed and before the first is written")
	queried()

	done, asked, told = publish()
	r.Equal(published{resources: 2, reports: 3, results: 4}, done)
	r.Equal(calls{Lists: 1}, asked)
	r.Empty(told, "every report is in place: nothing is said")
	r.Empty(queried())

	// The only report of a resource is gone.
	gone("app-8-0")
	done, asked, told = publish()
	r.Equal(published{resources: 2, reports: 3, results: 4, written: 1}, done)
	r.Equal(calls{Lists: 1, Creates: 1}, asked)
	r.Equal([]calls{{Lists: 1}}, told)
	r.Equal([][]int64{{8}}, queried(), "the findings of the resource whose report is gone are read, and no others")

	// Chunk 1 of a resource is gone: chunk 0 is there, marked with the revision the
	// resource has, and names two reports.
	gone("app-7-1")
	done, asked, told = publish()
	r.Equal(published{resources: 2, reports: 3, results: 4, written: 1}, done)
	r.Equal(calls{Lists: 1, Gets: 1, Creates: 1}, asked, "chunk 0 is read for what it holds, and the chunk that is gone is written")
	r.Len(told, 1)
	r.Equal([][]int64{{7}}, queried())

	// Chunk 0 of that resource is gone, and chunk 1 is not.
	gone("app-7-0")
	done, asked, told = publish()
	r.Equal(published{resources: 2, reports: 3, results: 4, written: 1}, done)
	r.Equal(calls{Lists: 1, Gets: 1, Creates: 1}, asked)
	r.Len(told, 1)
	r.Equal([][]int64{{7}}, queried())

	done, asked, told = publish()
	r.Equal(published{resources: 2, reports: 3, results: 4}, done)
	r.Equal(calls{Lists: 1}, asked)
	r.Empty(told)

	// What the caller answers with ends the publication before anything is written.
	gone("app-8-0")
	refused := errors.New("the status could not be written")
	before := f.calls.now()
	_, err := f.reports.publish(ctx, policy, id, testScope, true, func(context.Context) error { return refused })
	r.ErrorIs(err, refused)
	r.Equal(calls{Lists: 1}, f.calls.since(before))
}

func TestResultsOf(t *testing.T) {
	chunk := func(results string) *chunkMeta {
		meta := &chunkMeta{}
		if results != "" {
			meta.SetAnnotations(map[string]string{annotationResults: results})
		}
		return meta
	}
	tests := []struct {
		name    string
		chunks  map[int]*chunkMeta
		want    int
		counted bool
	}{
		{"no reports", nil, 0, true},
		{"one report without results", map[int]*chunkMeta{0: chunk("0")}, 0, true},
		{"the sum over the chunks", map[int]*chunkMeta{0: chunk("500"), 1: chunk("500"), 2: chunk("200")}, 1200, true},
		{"a report that does not say", map[int]*chunkMeta{0: chunk("500"), 1: chunk("")}, 0, false},
		{"a report that says no number", map[int]*chunkMeta{0: chunk("many")}, 0, false},
		{"a report that says a negative number", map[int]*chunkMeta{0: chunk("-1")}, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, counted := resultsOf(tc.chunks)
			require.Equal(t, tc.counted, counted)
			require.Equal(t, tc.want, got)
		})
	}
}

// A publication or a deletion that failed because the server of the reports was away is
// repeated with a backoff of minutes. The poll that finds the server back has every
// ScanPolicy reconciled at once.
func TestReportsWakeEveryPolicyWhenTheClusterAnswersAgain(t *testing.T) {
	r := require.New(t)
	f := newReportsFixture(t, scanPolicyObject("team-a", "app"), scanPolicyObject("team-b", "lib"))
	f.service.setScanners(odgv2.Scanner{Name: "trivy", Healthy: true, FindingTypes: []string{}})
	app, lib := client.ObjectKey{Namespace: "team-a", Name: "app"}, client.ObjectKey{Namespace: "team-b", Name: "lib"}
	everyone := []string{"team-a/app", "team-b/lib"}

	r.Empty(f.tick(t), "a cluster that answers from the start owes nobody anything")
	scanners := &openreportsv1alpha1.ClusterReport{}
	r.NoError(f.cluster.Get(t.Context(), client.ObjectKey{Name: scannersReport}, scanners))
	r.Len(scanners.Results, 1)
	r.Empty(f.tick(t))
	f.reports.confirm(app, tally{})
	f.reports.confirm(lib, tally{})

	f.calls.fail(errAway)
	r.Empty(f.tick(t))
	r.Empty(f.tick(t), "nobody is woken while the cluster does not answer")
	r.True(f.reports.isCompared(app), "what the objects say about their reports is believed while the cluster is away")

	f.calls.fail(nil)
	r.ElementsMatch(everyone, f.tick(t), "the poll that finds the cluster answering again")
	r.False(f.reports.isCompared(app), "a server that was away may be back without the reports: they are compared, not believed")
	r.False(f.reports.isCompared(lib))
	r.False(f.reports.isDoubted(app), "by their marks: nothing says that they are others")
	r.Empty(f.tick(t), "and that poll only")

	// A wake-up that did not reach every object is owed to the next poll.
	f.calls.fail(errAway)
	r.Empty(f.tick(t))
	f.calls.fail(nil)
	var reached []string
	f.reports.tick(t.Context(), func(_ context.Context, key client.ObjectKey) error {
		reached = append(reached, key.String())
		return errors.New("the controller is stopping")
	})
	r.Len(reached, 1)
	r.ElementsMatch(everyone, f.tick(t))
	r.Empty(f.tick(t))
}

func TestReportsWakeEveryPolicyWhenTheAPIAppears(t *testing.T) {
	r := require.New(t)
	f := newReportsFixture(t, scanPolicyObject("team-a", "app"))
	f.served.Store(false)

	r.Empty(f.tick(t))
	r.Empty(f.tick(t))
	r.EqualValues(2, f.asked.Load(), "a cluster without the API is asked again at every poll")
	r.True(apierrors.IsNotFound(f.cluster.Get(t.Context(), client.ObjectKey{Name: scannersReport}, &openreportsv1alpha1.ClusterReport{})),
		"nothing is written into a cluster that does not serve the API")

	f.served.Store(true)
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.Empty(f.tick(t))
	r.EqualValues(3, f.asked.Load(), "a cluster that serves the API is not asked again")
	r.NoError(f.cluster.Get(t.Context(), client.ObjectKey{Name: scannersReport}, &openreportsv1alpha1.ClusterReport{}))

	// The API is gone again: a request for the report says so, and the question is open.
	f.served.Store(false)
	f.calls.fail(errNoResource)
	r.Empty(f.tick(t))
	f.calls.fail(nil)
	r.Empty(f.tick(t))
	r.EqualValues(4, f.asked.Load())
	f.served.Store(true)
	r.Equal([]string{"team-a/app"}, f.tick(t))
}

// The reports a cluster serves need not stay the ones the controller wrote: an
// aggregated server stops and the custom resource definitions take over, or it comes
// back. The ClusterReport about the scanners is gone then, or another object.
func TestReportsNoticeAnotherStore(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	f := newReportsFixture(t, scanPolicyObject("team-a", "app"))
	key := client.ObjectKey{Namespace: "team-a", Name: "app"}
	scanners := func() *openreportsv1alpha1.ClusterReport {
		t.Helper()
		report := &openreportsv1alpha1.ClusterReport{}
		r.NoError(f.cluster.Get(ctx, client.ObjectKey{Name: scannersReport}, report))
		return report
	}

	r.Empty(f.tick(t), "the first report about the scanners is no other one than before")
	r.Empty(f.tick(t))
	r.False(f.reports.isDoubted(key))
	first := scanners().UID
	r.NotEmpty(first)

	// The reports are gone: the cluster serves an empty store.
	r.NoError(f.cluster.Delete(ctx, scanners()))
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.True(f.reports.isDoubted(key), "what the object says about its reports is not trusted")
	r.NotEqual(first, scanners().UID, "the report about the scanners is written into the store that is served now")
	r.Empty(f.tick(t))
	r.True(f.reports.isDoubted(key), "until its reports were compared with what they are to say")
	f.reports.confirm(key, tally{})
	r.False(f.reports.isDoubted(key))
	r.True(f.reports.isCompared(key))

	// The store before is back, with the report about the scanners it had.
	r.NoError(f.cluster.Delete(ctx, scanners()))
	other := &openreportsv1alpha1.ClusterReport{ObjectMeta: metav1.ObjectMeta{Name: scannersReport, UID: first}}
	r.NoError(f.cluster.Create(ctx, other))
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.True(f.reports.isDoubted(key))
	r.False(f.reports.isCompared(key))
	r.Empty(f.tick(t))

	// A ScanPolicy that is deleted is no longer doubted: there is nothing to compare.
	_, err := f.reports.remove(ctx, scanPolicyObject("team-a", "app"))
	r.NoError(err)
	r.False(f.reports.isDoubted(key))
}

// reports-server answers "not found" for every report while its database is away or
// has lost its tables, and fails every write. That is no sign of another store: a
// database that is back with its reports has them compared by their marks, like after
// any outage. Only a store that takes the report in place of the one that is gone is
// another one.
func TestReportsTakeAStoreThatTakesNoReportForNoOtherStore(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	f := newReportsFixture(t, scanPolicyObject("team-a", "app"))
	key := client.ObjectKey{Namespace: "team-a", Name: "app"}
	var (
		writes  []string
		failing string
	)
	f.reports.writer = recordingWriter{Writer: f.reports.writer, writes: &writes, failing: &failing}
	// away takes the report about the scanners away and lets none be written, and
	// returns the report as it was.
	away := func() *openreportsv1alpha1.ClusterReport {
		t.Helper()
		scanners := &openreportsv1alpha1.ClusterReport{}
		r.NoError(f.cluster.Get(ctx, client.ObjectKey{Name: scannersReport}, scanners))
		r.NoError(f.cluster.Delete(ctx, scanners))
		failing = "create " + scannersReport
		r.Empty(f.tick(t), "nobody is woken while the cluster takes no report")
		r.Empty(f.tick(t))
		r.False(f.reports.isDoubted(key), "a report that is not found and cannot be written says nothing about the store")
		r.True(f.reports.isCompared(key), "what the object says about its reports is believed while the cluster is away")
		return scanners
	}

	r.Empty(f.tick(t))
	f.reports.confirm(key, tally{})

	// The database is back with what it had.
	kept := away()
	failing = ""
	kept.ResourceVersion = ""
	r.NoError(f.cluster.Create(ctx, kept))
	r.Equal([]string{"team-a/app"}, f.tick(t), "the poll that finds the cluster answering again")
	r.False(f.reports.isDoubted(key), "the report about the scanners is the one of before: the reports are compared by their marks")
	r.False(f.reports.isCompared(key))
	f.reports.confirm(key, tally{})
	r.Empty(f.tick(t))

	// The database is back without its reports: the one about the scanners is written
	// in place of the one that is gone.
	lost := away()
	failing = ""
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.True(f.reports.isDoubted(key), "every result is compared: the reports are in another store than before")
	written := &openreportsv1alpha1.ClusterReport{}
	r.NoError(f.cluster.Get(ctx, client.ObjectKey{Name: scannersReport}, written))
	r.NotEqual(lost.UID, written.UID)
	r.Empty(f.tick(t))
}

// A ScanPolicy that was deleted while the cluster did not serve its reports left them
// behind. They are deleted when they are found: at the start, whenever the reports may
// be others than before, and every reportsCheckInterval.
func TestReportsInspectDeletesOrphans(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	f := newReportsFixture(t, scanPolicyObject("team-a", "app"))
	clock := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	f.reports.now = func() time.Time { return clock }

	report := func(namespace, name string, labels map[string]string) {
		t.Helper()
		r.NoError(f.cluster.Create(ctx, &openreportsv1alpha1.Report{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		}))
	}
	of := func(policy string) map[string]string {
		return map[string]string{labelManagedBy: managedBy, labelPolicy: policy, labelResourceID: "1", labelChunk: "0"}
	}
	names := func() []string {
		t.Helper()
		list := &openreportsv1alpha1.ReportList{}
		r.NoError(f.cluster.List(ctx, list))
		out := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			out = append(out, item.Namespace+"/"+item.Name)
		}
		slices.Sort(out)
		return out
	}

	report("team-a", "app-1-0", of("app"))
	report("team-a", "gone-1-0", of("gone"))
	report("team-b", "app-1-0", of("app"))
	report("team-a", "kyverno", map[string]string{labelManagedBy: "kyverno"})
	report("team-a", "by-hand", map[string]string{labelPolicy: "gone"})
	report("team-a", "unlabelled", map[string]string{labelManagedBy: managedBy})

	r.Empty(f.tick(t), "looking for orphans wakes nobody")
	r.Equal([]string{"team-a/app-1-0", "team-a/by-hand", "team-a/kyverno", "team-a/unlabelled"}, names(),
		"the reports of the controller whose ScanPolicy is gone are deleted: one of another name, and one of another namespace")

	// Not at every poll.
	report("team-a", "gone-2-0", of("gone"))
	before := f.calls.now().Lists
	r.Empty(f.tick(t))
	r.Equal(before, f.calls.now().Lists)
	r.Contains(names(), "team-a/gone-2-0")

	// Every reportsCheckInterval, without a reason.
	clock = clock.Add(reportsCheckInterval)
	r.Empty(f.tick(t))
	r.NotContains(names(), "team-a/gone-2-0")

	// When the reports may be others than before.
	report("team-a", "gone-3-0", of("gone"))
	scanners := &openreportsv1alpha1.ClusterReport{}
	r.NoError(f.cluster.Get(ctx, client.ObjectKey{Name: scannersReport}, scanners))
	r.NoError(f.cluster.Delete(ctx, scanners))
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.NotContains(names(), "team-a/gone-3-0")

	// A cluster that does not answer keeps the search owed.
	report("team-a", "gone-4-0", of("gone"))
	clock = clock.Add(reportsCheckInterval)
	f.calls.fail(errAway)
	r.Empty(f.tick(t))
	f.calls.fail(nil)
	f.tick(t)
	r.NotContains(names(), "team-a/gone-4-0")
}

// A report somebody deleted is missed by the inspection, which counts the reports of
// every ScanPolicy against what the last publication left, and has the object
// reconciled.
func TestReportsInspectFindsReportsThatAreGone(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	app, lib := scanPolicyObject("team-a", "app"), scanPolicyObject("team-b", "lib")
	f := newReportsFixture(t, app, lib)
	clock := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	f.reports.now = func() time.Time { return clock }
	f.reports.limit = 2

	// publish runs a publication for the object and has its outcome remembered, as a
	// reconciliation does.
	publish := func(policy *v1alpha1.ScanPolicy) tally {
		t.Helper()
		key := client.ObjectKeyFromObject(policy)
		f.reports.begin(key)
		done, err := f.reports.publish(ctx, policy, odgv2.PolicyID("kind", policy.Namespace, policy.Name), testScope, true, nil)
		r.NoError(err)
		f.reports.confirm(key, done.tally())
		return done.tally()
	}
	gone := func(namespace, name string) {
		t.Helper()
		r.NoError(f.cluster.Delete(ctx, &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}))
	}
	// inspection runs the poll after the next inspection is due, and returns the
	// objects it woke and the lists it made.
	inspection := func() ([]string, int) {
		t.Helper()
		clock = clock.Add(reportsCheckInterval)
		before := f.calls.now()
		woken := f.tick(t)
		return woken, f.calls.since(before).Lists
	}

	f.service.setReports(odgv2.PolicyID("kind", "team-a", "app"), resourceReport(testTenant, 7, "image", "trivy"))
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4), vulnerability(testTenant, 2, "HIGH", 4), vulnerability(testTenant, 3, "HIGH", 4))
	f.service.setReports(odgv2.PolicyID("kind", "team-b", "lib"), resourceReport(testTenant, 8, "chart", "trivy"))
	f.service.setFindings(8, vulnerability(testTenant, 4, "LOW", 1))

	r.Empty(f.tick(t), "the inspection of the start: nothing was compared yet, and nobody is woken")
	r.Equal(tally{reports: 2, results: 3}, publish(app))
	r.Equal(tally{reports: 1, results: 1}, publish(lib))

	before := f.calls.now()
	r.Empty(f.tick(t))
	r.Zero(f.calls.since(before).Lists, "no report is listed between two inspections")
	woken, lists := inspection()
	r.Empty(woken, "every report is in place")
	r.Equal(1, lists, "one list of the metadata of all reports of the controller, whatever the number of objects")

	// A report beyond chunk 0 is gone.
	gone("team-a", "app-7-1")
	r.Empty(f.tick(t), "not looked for with every poll")
	woken, lists = inspection()
	r.Equal([]string{"team-a/app"}, woken, "the object whose report is gone is reconciled, and no other")
	r.Equal(1, lists)
	r.False(f.reports.isCompared(client.ObjectKeyFromObject(app)), "what it says about its reports is no longer believed")
	r.True(f.reports.isCompared(client.ObjectKeyFromObject(lib)))
	r.Empty(f.tick(t), "it is woken once")
	publish(app)
	woken, _ = inspection()
	r.Empty(woken, "the report is back")

	// The only report of an object is gone.
	gone("team-b", "lib-8-0")
	woken, _ = inspection()
	r.Equal([]string{"team-b/lib"}, woken)
	publish(lib)

	// A report that lost what it says about its results is none to count by.
	stale := &openreportsv1alpha1.Report{}
	r.NoError(f.cluster.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "app-7-0"}, stale))
	delete(stale.Annotations, annotationResults)
	r.NoError(f.cluster.Update(ctx, stale))
	woken, _ = inspection()
	r.Equal([]string{"team-a/app"}, woken)
	publish(app)

	// A wake-up that did not reach the object is owed to the next poll.
	gone("team-a", "app-7-0")
	clock = clock.Add(reportsCheckInterval)
	f.reports.tick(ctx, func(context.Context, client.ObjectKey) error { return errors.New("the controller is stopping") })
	r.Equal([]string{"team-a/app"}, f.tick(t))
	r.Empty(f.tick(t))
	publish(app)

	// What a publication left after the reports were listed is newer than the list: an
	// object that was published meanwhile is not taken for one that lost reports.
	_, due := f.reports.inspectionDue()
	r.False(due)
	clock = clock.Add(reportsCheckInterval)
	believed, due := f.reports.inspectionDue()
	r.True(due)
	found, _, err := f.reports.inspect(ctx)
	r.NoError(err)
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4))
	r.Equal(tally{reports: 1, results: 1}, publish(app))
	r.Empty(f.reports.inspected(believed, found))
	r.True(f.reports.isCompared(client.ObjectKeyFromObject(app)))

	// An object that is deleted is forgotten: nothing of it is left to be missed.
	_, err = f.reports.remove(ctx, lib)
	r.NoError(err)
	woken, _ = inspection()
	r.Empty(woken)
}

// What keeps a ScanPolicy that is being deleted, and what does not.
func TestReportsRemove(t *testing.T) {
	policy := scanPolicyObject("team-a", "app")
	// publish leaves two reports of the policy in the cluster of the fixture.
	publish := func(t *testing.T, f *reportsFixture) {
		t.Helper()
		id := odgv2.PolicyID("kind", policy.Namespace, policy.Name)
		f.service.setReports(id, resourceReport(testTenant, 7, "image", "trivy"), resourceReport(testTenant, 8, "chart", "trivy"))
		f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4))
		done, err := f.reports.publish(t.Context(), policy, id, testScope, false, nil)
		require.NoError(t, err)
		require.Equal(t, published{resources: 2, reports: 2, results: 1, written: 2}, done)
	}
	left := func(t *testing.T, f *reportsFixture) int {
		t.Helper()
		list := &openreportsv1alpha1.ReportList{}
		require.NoError(t, f.cluster.List(t.Context(), list))
		return len(list.Items)
	}

	t.Run("the reports are deleted", func(t *testing.T) {
		f := newReportsFixture(t, policy)
		publish(t, f)
		deleted, err := f.reports.remove(t.Context(), policy)
		require.NoError(t, err)
		require.Equal(t, 2, deleted)
		require.Zero(t, left(t, f))
	})

	t.Run("a cluster that does not answer for the API keeps the object", func(t *testing.T) {
		f := newReportsFixture(t, policy)
		publish(t, f)
		f.calls.fail(errAway)
		_, err := f.reports.remove(t.Context(), policy)
		require.ErrorContains(t, err, "failed to list the reports of the scan policy")
		require.True(t, apierrors.IsServiceUnavailable(err))

		// Also a controller that started while the server was away, and has yet to find
		// out whether the cluster serves the API at all.
		restarted := newReportsFixture(t, policy)
		restarted.calls.fail(errAway)
		_, err = restarted.reports.remove(t.Context(), policy)
		require.ErrorContains(t, err, "failed to discover openreports.io/v1alpha1")

		f.calls.fail(nil)
		deleted, err := f.reports.remove(t.Context(), policy)
		require.NoError(t, err)
		require.Equal(t, 2, deleted)
	})

	t.Run("a cluster that does not let the controller delete keeps the object", func(t *testing.T) {
		f := newReportsFixture(t, policy)
		publish(t, f)
		f.calls.fail(apierrors.NewForbidden(schema.GroupResource{Group: "openreports.io", Resource: "reports"}, "", errors.New("no")))
		_, err := f.reports.remove(t.Context(), policy)
		require.True(t, apierrors.IsForbidden(err), "%v", err)
	})

	t.Run("a cluster that does not serve the API has nothing to delete", func(t *testing.T) {
		f := newReportsFixture(t, policy)
		f.served.Store(false)
		deleted, err := f.reports.remove(t.Context(), policy)
		require.NoError(t, err)
		require.Zero(t, deleted)
		require.Zero(t, f.calls.now().Lists, "it is not even asked for reports")
	})

	t.Run("a cluster that no longer serves the API lets the object go", func(t *testing.T) {
		f := newReportsFixture(t, policy)
		publish(t, f)
		// The controller remembers that the cluster serves the API; the cluster answers
		// that it has no such resource.
		f.served.Store(false)
		f.calls.fail(errNoResource)
		deleted, err := f.reports.remove(t.Context(), policy)
		require.NoError(t, err)
		require.Zero(t, deleted)

		f.calls.fail(nil)
		served, err := f.reports.isServed(t.Context())
		require.NoError(t, err)
		require.False(t, served, "the answer is remembered")
	})
}

// The reports name the object the ScanPolicy refers to by its UID. When that object is
// another one of the same name, every report is written for it, although no resource
// changed; and what was published for is remembered, for a reconciliation to ask.
func TestPublishFollowsTheScope(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	policy := scanPolicyObject("team-a", "app")
	policy.Spec.ComponentRef = &corev1.LocalObjectReference{Name: "app"}
	f := newReportsFixture(t, policy)
	id := odgv2.PolicyID("kind", policy.Namespace, policy.Name)
	key := client.ObjectKeyFromObject(policy)
	f.service.setReports(id, resourceReport(testTenant, 7, "image", "trivy"), resourceReport(testTenant, 8, "chart", "trivy"))
	f.service.setFindings(7, vulnerability(testTenant, 1, "HIGH", 4))

	// scopes returns the UID of the scope of every report, by its name, and checks that
	// the report says the same in its annotations, where a publication looks.
	scopes := func() map[string]types.UID {
		t.Helper()
		list := &openreportsv1alpha1.ReportList{}
		r.NoError(f.cluster.List(ctx, list))
		out := make(map[string]types.UID, len(list.Items))
		for _, report := range list.Items {
			r.NotNil(report.Scope, report.Name)
			r.Equal(v1alpha1.KindComponent, report.Scope.Kind)
			r.Equal("app", report.Scope.Name)
			r.Empty(report.Scope.ResourceVersion, "the scope is the object, not a state of it")
			r.Equal(string(report.Scope.UID), report.Annotations[annotationScope], report.Name)
			out[report.Name] = report.Scope.UID
		}
		return out
	}
	// ids returns the id of every result, by the name of its report.
	ids := func() map[string][]string {
		t.Helper()
		list := &openreportsv1alpha1.ReportList{}
		r.NoError(f.cluster.List(ctx, list))
		out := map[string][]string{}
		for _, report := range list.Items {
			for _, result := range report.Results {
				out[report.Name] = append(out[report.Name], result.Properties[propertyResultID])
			}
		}
		return out
	}

	r.False(f.reports.hasScope(key, testScope), "nothing was published by this process")
	done, err := f.reports.publish(ctx, policy, id, testScope, false, nil)
	r.NoError(err)
	r.Equal(published{resources: 2, reports: 2, results: 1, written: 2}, done)
	r.Equal(map[string]types.UID{"app-7-0": testScope, "app-8-0": testScope}, scopes())
	r.True(f.reports.hasScope(key, testScope))
	before := ids()
	r.Len(before["app-7-0"], 1)
	r.Regexp(`^[0-9a-f]{32}$`, before["app-7-0"][0])

	// The same object: nothing is read and nothing is written.
	calls := f.calls.now()
	done, err = f.reports.publish(ctx, policy, id, testScope, true, nil)
	r.NoError(err)
	r.Equal(published{resources: 2, reports: 2, results: 1}, done)
	r.Equal(1, f.calls.since(calls).Lists)
	r.Zero(f.calls.since(calls).Creates + f.calls.since(calls).Updates)

	// The Component was deleted and created again: the reports are written for the
	// object that is there now, and their results are the ones they were.
	const recreated = types.UID("uid-of-the-component-created-anew")
	r.False(f.reports.hasScope(key, recreated))
	told := 0
	done, err = f.reports.publish(ctx, policy, id, recreated, true, func(context.Context) error {
		told++
		return nil
	})
	r.NoError(err)
	r.Equal(published{resources: 2, reports: 2, results: 1, written: 2}, done)
	r.Equal(1, told, "reports that name another object are not the ones that are to be there")
	r.Equal(map[string]types.UID{"app-7-0": recreated, "app-8-0": recreated}, scopes())
	r.True(f.reports.hasScope(key, recreated))
	r.False(f.reports.hasScope(key, testScope))
	r.Equal(before, ids(), "a result keeps its id")

	f.reports.forget(key)
	r.False(f.reports.hasScope(key, recreated), "the ScanPolicy is gone")
}
