package scanpolicy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/event"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
)

// waitBound is how long a test waits for something that is expected to happen.
const waitBound = 30 * time.Second

// mirrored returns a policy as the controller of the given cluster puts it.
func mirrored(cluster, namespace, name string) odgv2.ScanPolicy {
	return odgv2.ScanPolicy{
		ID:     PolicyID(cluster, namespace, name),
		Tenant: Tenant(cluster, namespace),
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
		last = fake.change(PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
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
	fake.change(PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
	r.Equal([]string{"team-a/web"}, receive(t, poller.Events(), 1))

	// Nobody takes the next event: the poller waits with it, and still stops when told to.
	fake.change(PolicyID("kind", "team-a", "web"), func(*odgv2.ScanPolicy) {})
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
