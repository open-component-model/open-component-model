package scanpolicy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// waitBound is how long a test waits for something that is expected to happen.
const waitBound = 30 * time.Second

// mirrored returns a policy as the controller of the given cluster puts it.
func mirrored(cluster, namespace, name string) odgv2.ScanPolicy {
	return odgv2.ScanPolicy{
		ID:     odgv2.PolicyID(cluster, namespace, name),
		Tenant: odgv2.Tenant(cluster, namespace),
		Origin: odgv2.Origin{Cluster: cluster, Namespace: namespace, Name: name},
	}
}

// receive reads n events, failing the test when they do not arrive.
func receive(t *testing.T, events <-chan event.GenericEvent, n int) []string {
	t.Helper()
	got := make([]string, 0, n)
	for range n {
		select {
		case e := <-events:
			got = append(got, e.Object.GetNamespace()+"/"+e.Object.GetName())
		case <-time.After(waitBound):
			require.FailNow(t, "no event", "got %v, waiting for %d", got, n)
		}
	}
	return got
}

func TestNewPoller(t *testing.T) {
	_, api, stop, err := newFakeService()
	require.NoError(t, err)
	t.Cleanup(stop)

	_, err = NewPoller(nil, "kind", time.Second)
	require.ErrorContains(t, err, "client")
	_, err = NewPoller(api, "", time.Second)
	require.ErrorContains(t, err, "cluster id")
	_, err = NewPoller(api, "kind", 0)
	require.ErrorContains(t, err, "poll interval")

	poller, err := NewPoller(api, "kind", time.Second)
	require.NoError(t, err)
	require.True(t, poller.NeedLeaderElection(), "the poller runs where the controller runs")
	require.Zero(t, cap(poller.events), "an event is handed over, not queued")
}

func TestPollerSendsOneEventPerChangedPolicy(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	fake.add(mirrored("kind", "team-a", "web"))    // revision 1
	fake.add(mirrored("kind", "team-a", "worker")) // revision 2
	fake.add(mirrored("kind", "team-b", "web"))    // revision 3
	fake.add(mirrored("other", "team-a", "web"))   // revision 4, another cluster
	fake.add(odgv2.ScanPolicy{ID: "by-hand"})      // revision 5, no mirror of an object
	// Pages of two: the three policies of this cluster need two requests.
	fake.setPageSize(2)

	poller, err := NewPoller(api, "kind", time.Hour)
	r.NoError(err)

	polled := make(chan error, 1)
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/web", "team-a/worker", "team-b/web"}, receive(t, poller.Events(), 3))
	r.NoError(<-polled)

	r.Equal(int64(3), poller.cursor, "the cursor is the highest revision of the cluster")
	r.Equal([]listCall{
		{OriginCluster: "kind", SinceRevision: 0},
		{OriginCluster: "kind", SinceRevision: 0, PageToken: "2"},
	}, fake.listed())

	// Nothing changed: the next poll asks for what is newer and sends nothing.
	r.NoError(poller.poll(t.Context()))
	r.Equal(listCall{OriginCluster: "kind", SinceRevision: 3}, fake.listed()[2])

	// A policy that changed five times since the last poll is one event.
	var last int64
	for range 5 {
		last = fake.change(odgv2.PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
	}
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))
	r.NoError(<-polled)
	r.Equal(last, poller.cursor)

	select {
	case e := <-poller.Events():
		r.FailNow("unexpected event", "%v", e)
	default:
	}
}

func TestPollerRepeatsAFailedPoll(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	fake.add(mirrored("kind", "team-a", "web"))
	fake.setUnavailable(true)

	poller, err := NewPoller(api, "kind", time.Hour)
	r.NoError(err)

	err = poller.poll(t.Context())
	r.ErrorContains(err, "failed to list scan policies")
	var answered *ResponseError
	r.ErrorAs(err, &answered)
	r.Equal(500, answered.Status)
	r.Equal(odgv2.ErrorCodeInternal, answered.Code)
	r.Zero(poller.cursor, "a failed poll leaves the cursor where it was")

	fake.setUnavailable(false)
	polled := make(chan error, 1)
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))
	r.NoError(<-polled)
	r.Equal(int64(1), poller.cursor)
}

func TestPollerRuns(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	fake.add(mirrored("kind", "team-a", "web"))
	fake.setUnavailable(true)

	poller, err := NewPoller(api, "kind", 20*time.Millisecond)
	r.NoError(err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- poller.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitBound):
		}
	})

	// The service being away does not end the poller: it asks again at the next interval.
	r.Eventually(func() bool { return len(fake.listed()) >= 3 }, waitBound, 5*time.Millisecond)
	fake.setUnavailable(false)
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))

	// A later change arrives without anything asking for it.
	fake.change(odgv2.PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))

	// Nobody takes the next event: the poller waits with it, and still stops when told to.
	fake.change(odgv2.PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
	before := len(fake.listed())
	r.Eventually(func() bool { return len(fake.listed()) > before }, waitBound, 5*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		r.NoError(err)
		done <- nil
	case <-time.After(waitBound):
		r.FailNow("the poller did not stop")
	}
}

// none fails the test when an event is waiting.
func none(t *testing.T, events <-chan event.GenericEvent) {
	t.Helper()
	select {
	case e := <-events:
		require.FailNow(t, "unexpected event", "%s/%s", e.Object.GetNamespace(), e.Object.GetName())
	default:
	}
}

// A poller whose reconciler takes what it lists sends no events for its first poll: the
// reconciliations of all objects wait for that poll and find what it listed.
func TestPollerHandsOverWhatItLists(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	web, worker := mirrored("kind", "team-a", "web"), mirrored("kind", "team-a", "worker")
	fake.add(web)
	fake.add(worker)

	poller, err := NewPoller(api, "kind", time.Hour)
	r.NoError(err)
	poller.handOver()

	// A reconciliation waits for the first poll: it does not go on with nothing.
	waiting, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = poller.take(waiting, web.ID)
	r.ErrorIs(err, context.Canceled)

	taken := make(chan *odgv2.ScanPolicy, 1)
	go func() {
		policy, _ := poller.take(t.Context(), web.ID)
		taken <- policy
	}()

	// Nobody receives: a poll that sent events would not return.
	r.NoError(poller.poll(t.Context()))
	none(t, poller.Events())
	select {
	case <-taken:
		r.FailNow("a reconciliation went on before the first poll had ended")
	default:
	}
	poller.endFirst()

	select {
	case policy := <-taken:
		r.NotNil(policy)
		r.Equal(web.ID, policy.ID)
		r.Equal(int64(1), policy.SummaryRevision)
	case <-time.After(waitBound):
		r.FailNow("the reconciliation did not go on after the first poll")
	}

	// What was taken is gone; what was not is still there.
	policy, err := poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.Nil(policy)
	policy, err = poller.take(t.Context(), worker.ID)
	r.NoError(err)
	r.Equal(worker.ID, policy.ID)
	policy, err = poller.take(t.Context(), "kind.team-a.unknown")
	r.NoError(err)
	r.Nil(policy)

	// Later polls wake the objects, and what they listed waits for the reconciliation.
	revision := fake.change(web.ID, func(stored *odgv2.ScanPolicy) { stored.LastError = "no such component" })
	polled := make(chan error, 1)
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))
	r.NoError(<-polled)
	policy, err = poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.Equal(revision, policy.SummaryRevision)
	r.Equal("no such component", policy.LastError)

	// Of a policy whose object is gone nothing is kept.
	fake.change(web.ID, func(*odgv2.ScanPolicy) {})
	go func() { polled <- poller.poll(t.Context()) }()
	receive(t, poller.Events(), 1)
	r.NoError(<-polled)
	poller.forget(web.ID)
	policy, err = poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.Nil(policy)
}

// A first poll that fails lets the reconciliations go on; the next one starts from
// revision 0 again and wakes the objects, because reconciliations ran meanwhile.
func TestPollerWakesAfterAFailedFirstPoll(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	fake.add(mirrored("kind", "team-a", "web"))
	fake.setUnavailable(true)

	poller, err := NewPoller(api, "kind", 20*time.Millisecond)
	r.NoError(err)
	poller.handOver()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- poller.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitBound):
		}
	})

	// The reconciliation goes on although nothing could be listed.
	policy, err := poller.take(t.Context(), odgv2.PolicyID("kind", "team-a", "web"))
	r.NoError(err)
	r.Nil(policy)

	fake.setUnavailable(false)
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))
}

// What a poll lists of a policy may be older than a put that was made while the poll
// was under way: a reconciliation must not take it for what the service stores.
func TestPollerDropsAListingThatMayPredateAPut(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	web := mirrored("kind", "team-a", "web")
	fake.add(web)

	poller, err := NewPoller(api, "kind", time.Hour)
	r.NoError(err)
	poller.endFirst()
	poll := func() {
		t.Helper()
		polled := make(chan error, 1)
		go func() { polled <- poller.poll(t.Context()) }()
		receive(t, poller.Events(), 1)
		r.NoError(<-polled)
	}

	// The policy is put after the poll started and before a reconciliation takes what
	// the poll listed.
	poll()
	poller.wasPut(web.ID)
	policy, err := poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.Nil(policy, "the poll may have listed the policy before it was put")

	// A poll that started after the put lists what the put left.
	fake.change(web.ID, func(*odgv2.ScanPolicy) {})
	poll()
	policy, err = poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.NotNil(policy)

	// A put of another policy says nothing about this one.
	fake.change(web.ID, func(*odgv2.ScanPolicy) {})
	poll()
	poller.wasPut("kind.team-a.worker")
	policy, err = poller.take(t.Context(), web.ID)
	r.NoError(err)
	r.NotNil(policy)
}

// A cluster that is configured with the cluster id of another one is not woken for the
// policies of the other.
func TestPollerLeavesThePoliciesOfAnotherClusterAlone(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	own := mirrored("kind", "team-a", "own")
	own.Origin.ClusterUID = "uid-1"
	unmarked := mirrored("kind", "team-a", "unmarked")
	foreign := mirrored("kind", "team-a", "foreign")
	foreign.Origin.ClusterUID = "uid-2"
	misnamed := mirrored("kind", "team-a", "misnamed")
	misnamed.ID = "kind.team-b.misnamed"
	for _, policy := range []odgv2.ScanPolicy{own, unmarked, foreign, misnamed} {
		fake.add(policy)
	}

	poller, err := NewPoller(api, "kind", time.Hour, WithClusterUID("uid-1"))
	r.NoError(err)
	polled := make(chan error, 1)
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/own", "team-a/unmarked"}, receive(t, poller.Events(), 2))
	r.NoError(<-polled)
	r.Equal(int64(4), poller.cursor, "the cursor passes the policies that are not this cluster's")

	poller.endFirst()
	policy, err := poller.take(t.Context(), foreign.ID)
	r.NoError(err)
	r.Nil(policy)
}

// The service assigns revisions while a poll goes through its pages: a policy that
// changes after it was listed is listed again on a later page, and none is passed over.
func TestPollerPagesWhileRevisionsAreAssigned(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	for _, name := range []string{"a", "b", "c"} {
		fake.add(mirrored("kind", "team-a", name)) // revisions 1, 2, 3
	}
	fake.setPageSize(1)
	fake.mu.Lock()
	fake.afterList = func(call listCall) {
		// After the first page, which lists a, a changes; after the second, d appears.
		switch call.PageToken {
		case "":
			if call.SinceRevision == 0 {
				fake.bump(odgv2.PolicyID("kind", "team-a", "a")) // revision 4
			}
		case "2":
			d := mirrored("kind", "team-a", "d")
			fake.revision++
			d.SummaryRevision = fake.revision // revision 5
			fake.policies[d.ID] = &d
		}
	}
	fake.mu.Unlock()

	poller, err := NewPoller(api, "kind", time.Hour)
	r.NoError(err)
	polled := make(chan error, 1)
	go func() { polled <- poller.poll(t.Context()) }()
	r.Equal([]string{"team-a/a", "team-a/b", "team-a/c", "team-a/a", "team-a/d"}, receive(t, poller.Events(), 5))
	r.NoError(<-polled)
	r.Equal(int64(5), poller.cursor)

	// What the reconciliation of a finds is the newest listing of it.
	poller.endFirst()
	policy, err := poller.take(t.Context(), odgv2.PolicyID("kind", "team-a", "a"))
	r.NoError(err)
	r.Equal(int64(4), policy.SummaryRevision)

	// Nothing is left over for the next poll.
	r.NoError(poller.poll(t.Context()))
	none(t, poller.Events())
}

// errReader fails every read.
type errReader struct{ err error }

func (r errReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func (r errReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}

func TestPollerSweepsOrphans(t *testing.T) {
	r := require.New(t)
	fake, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	const uid = "uid-1"
	policy := func(name, clusterUID string) odgv2.ScanPolicy {
		p := mirrored("kind", "team-a", name)
		p.Origin.ClusterUID = clusterUID
		fake.add(p)
		return p
	}
	kept := policy("kept", uid)         // its object is in the cache
	late := policy("late", uid)         // its object is in the cluster and not yet in the cache
	gone := policy("gone", uid)         // its object is gone
	stubborn := policy("stubborn", uid) // its object is gone and the service does not delete it at first
	unmarked := policy("unmarked", "")  // no object, and not known to be this cluster's
	policy("foreign", "uid-2")          // another cluster's
	fake.fail(stubborn.ID, odgv2.ErrorCodeInternal, "the database is away")

	object := func(name string) *v1alpha1.ScanPolicy {
		return &v1alpha1.ScanPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name}}
	}
	scheme := testScheme(t)
	cached := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(object("kept")).Build()
	live := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(object("kept"), object("late")).Build()

	_, err = NewPoller(api, "kind", time.Hour, func(p *Poller) { p.cached = cached })
	r.ErrorContains(err, "the orphan sweep needs a cached and a live reader")

	poller, err := NewPoller(api, "kind", time.Hour, WithClusterUID(uid), WithOrphanSweep(cached, live))
	r.NoError(err)
	poller.handOver()
	r.NoError(poller.poll(t.Context()))
	poller.endFirst()
	r.Empty(fake.deletes, "nothing is deleted before the list is complete")

	swept := make(chan struct{})
	go func() {
		defer close(swept)
		poller.sweep(t.Context())
	}()
	// The object of a policy that was deleted is woken, in case it was created just now.
	r.Equal([]string{"team-a/gone"}, receive(t, poller.Events(), 1))
	select {
	case <-swept:
	case <-time.After(waitBound):
		r.FailNow("the sweep did not end")
	}

	deleted := func(id string) bool {
		stored, _ := fake.stored(id)
		return stored.DeletedAt != nil
	}
	r.True(deleted(gone.ID))
	r.False(deleted(kept.ID), "its object exists")
	r.False(deleted(late.ID), "its object exists in the cluster, whatever the cache says")
	r.False(deleted(unmarked.ID), "a policy without the UID of this cluster is not known to be its own")
	r.False(deleted(stubborn.ID))
	r.Equal(1, fake.deletesOf(gone.ID))
	r.Zero(fake.deletesOf(unmarked.ID))
	r.Zero(fake.deletesOf(kept.ID))
	r.Zero(fake.deletesOf(late.ID))

	// No reconciliation takes what was listed of a policy without object.
	for _, id := range []string{gone.ID, unmarked.ID} {
		listed, err := poller.take(t.Context(), id)
		r.NoError(err)
		r.Nil(listed, id)
	}
	listed, err := poller.take(t.Context(), kept.ID)
	r.NoError(err)
	r.NotNil(listed)

	// What could not be deleted is tried again after the next poll, and only that.
	fake.heal(stubborn.ID)
	swept = make(chan struct{})
	go func() {
		defer close(swept)
		poller.sweep(t.Context())
	}()
	r.Equal([]string{"team-a/stubborn"}, receive(t, poller.Events(), 1))
	select {
	case <-swept:
	case <-time.After(waitBound):
		r.FailNow("the sweep did not end")
	}
	r.True(deleted(stubborn.ID))
	r.Equal(1, fake.deletesOf(gone.ID))
	r.Empty(poller.orphans)

	// A later poll from revision 0 is no reason to sweep again.
	r.True(poller.swept)

	// An object that cannot be looked up is not taken for gone.
	broken, err := NewPoller(api, "kind", time.Hour, WithClusterUID(uid), WithOrphanSweep(errReader{err: errors.New("the cache is away")}, live))
	r.NoError(err)
	broken.handOver()
	r.NoError(broken.poll(t.Context()))
	deletes := len(fake.deletes)
	broken.sweep(t.Context())
	r.Len(fake.deletes, deletes)
	r.NotEmpty(broken.orphans, "they are looked up again after the next poll")
}
