package scanpolicy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// pollPageSize is the number of scan policies asked for at once, the most the service
// gives.
const pollPageSize = 500

// Poller asks the service which scan policies of this cluster changed what a ScanPolicy
// object shows of them, and sends one event per such object.
//
// It is how a result reaches the cluster: the service knows nothing of the cluster and
// calls nobody. One request per interval finds every change, however many objects there
// are, so that no object is requeued on a timer and a status is written only when its
// summary changed.
//
// The poller remembers the highest summary revision it has seen and asks for greater
// ones. It starts at 0: its first poll lists every policy of the cluster.
//
// What a poll lists of a policy is kept until a reconciliation of its object takes it
// (see Reconciler.Poller): the reconciliation then knows what the service stores
// without asking, and puts only what differs. With a Reconciler that takes what is
// listed, the first poll sends no events. Every object is reconciled when a controller
// starts, each of those reconciliations waits until the first poll has ended, and so
// each finds what that poll listed: a start of the controller puts no policy that is
// stored as its object wants it.
//
// The first poll is also where orphans are found (see WithOrphanSweep). With a Reports
// (see WithReports), every poll is also when the cluster is asked again for the
// OpenReports API it did not serve, and when the report about the scanners is kept.
type Poller struct {
	api        odgv2.ClientWithResponsesInterface
	clusterID  string
	clusterUID string
	interval   time.Duration
	// timeout bounds one request; 0 is requestTimeout.
	timeout time.Duration
	// cached and live read ScanPolicy objects for the orphan sweep; nil without one.
	cached, live client.Reader
	// events is unbuffered: the poller waits until the controller took an event, and
	// never drops one.
	events chan event.GenericEvent
	// cursor is the highest summary revision of a poll that was handed over completely.
	cursor int64
	// swept says that a complete list of the policies was compared with the objects.
	swept bool
	// orphans are the mirrors whose objects are still to be looked up, or whose policy
	// could not be deleted yet.
	orphans []mirror
	// reports is what publishes OpenReports objects; nil without it.
	reports *Reports

	mu sync.Mutex
	// polls counts the polls that were started.
	polls int64
	// listed holds, by id, what the polls listed of a policy and no reconciliation
	// took yet.
	listed map[string]listing
	// puts holds, by id, the number of the poll that was the last one started when
	// the policy was put last.
	puts map[string]int64
	// handedOver says that reconciliations take what is listed and wait for the first
	// poll to do so.
	handedOver bool
	// first is closed when the first poll has ended, whether it worked or not.
	first     chan struct{}
	firstDone bool
}

// listing is a policy as a poll listed it.
type listing struct {
	policy *odgv2.ScanPolicy
	// poll is the number of the poll.
	poll int64
}

// mirror names a policy that mirrors a ScanPolicy object of this cluster.
type mirror struct {
	id  string
	key client.ObjectKey
	// own says that the origin of the policy carries the UID of this cluster.
	own bool
}

var (
	_ manager.Runnable               = (*Poller)(nil)
	_ manager.LeaderElectionRunnable = (*Poller)(nil)
)

// PollerOption configures a Poller.
type PollerOption func(*Poller)

// WithClusterUID tells the poller the UID of this cluster (see ClusterUID). A policy
// whose origin carries another one belongs to another cluster that is configured with
// the same cluster id: the poller wakes no object for it.
func WithClusterUID(uid string) PollerOption {
	return func(p *Poller) { p.clusterUID = uid }
}

// WithOrphanSweep makes the poller delete the scan policies of this cluster whose
// ScanPolicy object is gone: an object that lost its finalizer by hand, or that was
// deleted while its policy was being put, leaves a policy behind that the service keeps
// scanning. The first complete poll lists every policy of the cluster; each is looked
// up with cached, the cache of the manager, and one that is not found is looked up again
// with live, which reads the cluster itself, before it is deleted.
//
// Only a policy whose origin carries the UID of this cluster (WithClusterUID) is
// deleted: one without a UID may be the policy of another cluster with the same cluster
// id whose controller does not record one, and a missing object here says nothing
// about it.
func WithOrphanSweep(cached, live client.Reader) PollerOption {
	return func(p *Poller) { p.cached, p.live = cached, live }
}

// WithReports makes the poller do, after every poll, what a Reports has to do without
// a ScanPolicy that changed: ask the cluster again for the OpenReports API while it
// does not serve it, have every ScanPolicy reconciled when the API appeared, and keep
// the ClusterReport about the scanners of the service.
func WithReports(reports *Reports) PollerOption {
	return func(p *Poller) { p.reports = reports }
}

// NewPoller returns a poller for the scan policies that mirror objects of the cluster
// with the given id. It is added to the manager; its Events are the Events of the
// Reconciler.
func NewPoller(api odgv2.ClientWithResponsesInterface, clusterID string, interval time.Duration, opts ...PollerOption) (*Poller, error) {
	switch {
	case api == nil:
		return nil, errors.New("the client of the Open Delivery Gear service is required")
	case clusterID == "":
		return nil, errors.New("the cluster id is required")
	case interval <= 0:
		return nil, fmt.Errorf("invalid poll interval %s: must be greater than 0", interval)
	}
	p := &Poller{
		api:       api,
		clusterID: clusterID,
		interval:  interval,
		events:    make(chan event.GenericEvent),
		listed:    map[string]listing{},
		puts:      map[string]int64{},
		first:     make(chan struct{}),
	}
	for _, opt := range opts {
		opt(p)
	}
	if (p.cached == nil) != (p.live == nil) {
		return nil, errors.New("the orphan sweep needs a cached and a live reader")
	}
	return p, nil
}

// Events returns the channel the poller sends the changed objects on.
func (p *Poller) Events() <-chan event.GenericEvent {
	return p.events
}

// NeedLeaderElection makes the poller run on the leader only, as the controller it
// wakes does.
func (p *Poller) NeedLeaderElection() bool {
	return true
}

// Start polls at once and then at every interval until ctx is done. A failed poll is
// logged and repeated with the next one: the service being away is no reason to stop
// the manager.
func (p *Poller) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("scanpolicy-poller")
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		if err := p.poll(ctx); err != nil && ctx.Err() == nil {
			logger.Error(err, "failed to poll the scan policies that changed", "sinceRevision", p.cursor)
		}
		// Whatever the first poll found, the reconciliations that wait for it go on.
		p.endFirst()
		p.sweep(ctx)
		if p.reports != nil {
			p.reports.tick(ctx, p.wake)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// poll lists the policies with a summary revision above the cursor, page by page, keeps
// what it lists for the reconciliation of each, sends an event for each and then moves
// the cursor to the highest revision it saw. A policy has one revision, so that it is
// listed once however often it changed since the last poll. The cursor only moves after
// a complete poll: one that fails half way is repeated from where the last complete one
// ended, and the events it sends twice are harmless.
func (p *Poller) poll(ctx context.Context) error {
	// quiet is the first poll of a poller whose reconciler takes what is listed: the
	// reconciliations of all objects wait for it to end and need no event.
	number, quiet := p.begin()
	// A poll from revision 0 lists every policy: the one to look for orphans in.
	sweeping := p.cached != nil && !p.swept && p.cursor == 0
	var mirrors []mirror

	highest := p.cursor
	token := ""
	for {
		params := &odgv2.ListScanPoliciesParams{
			OriginCluster: &p.clusterID,
			SinceRevision: &p.cursor,
			PageSize:      new(pollPageSize),
		}
		if token != "" {
			params.PageToken = &token
		}
		response, err := p.list(ctx, params)
		if err == nil && response.JSON200 == nil {
			err = responseError(response.StatusCode(), response.Body)
		}
		if err != nil {
			return fmt.Errorf("failed to list scan policies: %w", err)
		}

		for i := range response.JSON200.Policies {
			policy := &response.JSON200.Policies[i]
			highest = max(highest, policy.SummaryRevision)
			found, ok := p.mirrorOf(policy)
			if !ok {
				continue
			}
			p.keep(policy, number)
			if sweeping {
				mirrors = append(mirrors, found)
			}
			if quiet {
				continue
			}
			if err := p.wake(ctx, found.key); err != nil {
				return err
			}
		}

		token = response.JSON200.NextPageToken
		if token == "" {
			break
		}
	}
	p.cursor = highest
	if sweeping {
		p.swept = true
		p.orphans = mirrors
	}
	return nil
}

// mirrorOf says whether a listed policy mirrors an object of this cluster, and names
// it. A policy that was put by hand, or by another cluster that is configured with the
// same cluster id, has no object to wake here.
func (p *Poller) mirrorOf(policy *odgv2.ScanPolicy) (mirror, bool) {
	origin := policy.Origin
	if origin.Cluster != p.clusterID || origin.Namespace == "" || origin.Name == "" ||
		policy.ID != odgv2.PolicyID(origin.Cluster, origin.Namespace, origin.Name) {
		return mirror{}, false
	}
	if origin.ClusterUID != "" && p.clusterUID != "" && origin.ClusterUID != p.clusterUID {
		return mirror{}, false
	}
	return mirror{
		id:  policy.ID,
		key: client.ObjectKey{Namespace: origin.Namespace, Name: origin.Name},
		own: p.clusterUID != "" && origin.ClusterUID == p.clusterUID,
	}, true
}

// wake sends the event that has the object with the key reconciled.
func (p *Poller) wake(ctx context.Context, key client.ObjectKey) error {
	changed := event.GenericEvent{Object: &v1alpha1.ScanPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
	}}
	select {
	case p.events <- changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// list asks for one page, bounded by the request timeout.
func (p *Poller) list(ctx context.Context, params *odgv2.ListScanPoliciesParams) (*odgv2.ListScanPoliciesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(p.timeout, requestTimeout))
	defer cancel()
	return p.api.ListScanPoliciesWithResponse(ctx, params)
}

// sweep looks up the object of every policy the complete poll listed, and of those a
// sweep before could not finish with. A policy whose object is gone is forgotten, and
// deleted in the service when it is this cluster's own. One that cannot be looked up or
// deleted now is kept for the sweep after the next poll.
func (p *Poller) sweep(ctx context.Context) {
	if len(p.orphans) == 0 {
		return
	}
	logger := log.FromContext(ctx).WithName("scanpolicy-poller")
	var again []mirror
	for i, candidate := range p.orphans {
		if ctx.Err() != nil {
			p.orphans = append(again, p.orphans[i:]...)
			return
		}
		exists, err := p.exists(ctx, candidate.key)
		if err != nil {
			logger.Error(err, "failed to look up the object of a scan policy", "policy", candidate.id)
			again = append(again, candidate)
			continue
		}
		if exists {
			continue
		}
		// No reconciliation takes what was listed of a policy without object.
		p.forget(candidate.id)
		if !candidate.own {
			continue
		}
		if err := deletePolicy(ctx, p.api, candidate.id, cmp.Or(p.timeout, requestTimeout)); err != nil {
			logger.Error(err, "failed to delete the scan policy of an object that is gone", "policy", candidate.id)
			again = append(again, candidate)
			continue
		}
		logger.Info("deleted the scan policy of an object that is gone", "policy", candidate.id,
			"namespace", candidate.key.Namespace, "name", candidate.key.Name)
		// An object that was created with this name just now is put again.
		if err := p.wake(ctx, candidate.key); err != nil {
			p.orphans = append(again, p.orphans[i+1:]...)
			return
		}
	}
	p.orphans = again
}

// exists reports whether the ScanPolicy object with the key exists. The cache of the
// manager answers for almost all; an object it does not have may be one it has not seen
// yet, so the cluster is asked before the answer is no.
func (p *Poller) exists(ctx context.Context, key client.ObjectKey) (bool, error) {
	for _, reader := range []client.Reader{p.cached, p.live} {
		err := reader.Get(ctx, key, &v1alpha1.ScanPolicy{})
		if err == nil {
			return true, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

// handOver tells the poller that the reconciliations of a controller take what it
// lists, and wait for its first poll to do so. It is called before the poller starts.
func (p *Poller) handOver() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handedOver = true
}

// begin starts a poll: it returns its number, and whether reconciliations are waiting
// for it, which they do for the first poll of a poller whose listings are taken.
func (p *Poller) begin() (number int64, waitedFor bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.polls++
	return p.polls, p.handedOver && !p.firstDone
}

// endFirst lets the reconciliations go on that wait for the first poll.
func (p *Poller) endFirst() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.firstDone {
		p.firstDone = true
		close(p.first)
	}
}

// keep remembers what the poll with the number listed of a policy until a
// reconciliation takes it. It keeps a copy: the page the policy came with is not held
// for the one policy.
func (p *Poller) keep(policy *odgv2.ScanPolicy, poll int64) {
	kept := *policy
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listed[kept.ID] = listing{policy: &kept, poll: poll}
}

// take waits until the first poll has ended and returns what the polls listed of the
// policy with the id since it was taken last, nil when that is nothing a reconciliation
// can build on.
//
// What is taken is gone: it describes the policy at one point in time, and the
// reconciliation that follows a later change must not find it. For the same reason a
// listing of a poll that had started when the policy was put last is not returned: the
// service may have listed the policy before it was put, and a reconciliation that took
// that for what the service stores would not put what the object says now.
func (p *Poller) take(ctx context.Context, id string) (*odgv2.ScanPolicy, error) {
	select {
	case <-p.first:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	found, ok := p.listed[id]
	delete(p.listed, id)
	if !ok || found.poll <= p.puts[id] {
		return nil, nil
	}
	return found.policy, nil
}

// wasPut notes that the policy with the id was put just now, whatever the answer was:
// what the polls that have started by now list of it is older than the put.
func (p *Poller) wasPut(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.puts[id] = p.polls
}

// forget drops what is known of the policy with the id: its object is gone.
func (p *Poller) forget(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.listed, id)
	delete(p.puts, id)
}
