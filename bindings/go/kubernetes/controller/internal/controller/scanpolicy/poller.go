package scanpolicy

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
// ones. It starts at 0, so that after a start every policy of the cluster is reconciled
// once.
type Poller struct {
	api       odgv2.ClientWithResponsesInterface
	clusterID string
	interval  time.Duration
	// events is unbuffered: the poller waits until the controller took an event, and
	// never drops one.
	events chan event.GenericEvent
	// cursor is the highest summary revision of a poll that was handed over completely.
	cursor int64
}

var (
	_ manager.Runnable               = (*Poller)(nil)
	_ manager.LeaderElectionRunnable = (*Poller)(nil)
)

// NewPoller returns a poller for the scan policies that mirror objects of the cluster
// with the given id. It is added to the manager; its Events are the Events of the
// Reconciler.
func NewPoller(api odgv2.ClientWithResponsesInterface, clusterID string, interval time.Duration) (*Poller, error) {
	switch {
	case api == nil:
		return nil, errors.New("the client of the Open Delivery Gear service is required")
	case clusterID == "":
		return nil, errors.New("the cluster id is required")
	case interval <= 0:
		return nil, fmt.Errorf("invalid poll interval %s: must be greater than 0", interval)
	}
	return &Poller{api: api, clusterID: clusterID, interval: interval, events: make(chan event.GenericEvent)}, nil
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
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// poll lists the policies with a summary revision above the cursor, page by page, sends
// an event for each and then moves the cursor to the highest revision it saw. A policy
// has one revision, so that it is listed once however often it changed since the last
// poll. The cursor only moves after a complete poll: one that fails half way is repeated
// from where the last complete one ended, and the events it sends twice are harmless.
func (p *Poller) poll(ctx context.Context) error {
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

		for _, policy := range response.JSON200.Policies {
			highest = max(highest, policy.SummaryRevision)
			// Only a mirror of an object of this cluster has an object to wake.
			if policy.Origin.Cluster != p.clusterID || policy.Origin.Namespace == "" || policy.Origin.Name == "" {
				continue
			}
			changed := event.GenericEvent{Object: &v1alpha1.ScanPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: policy.Origin.Namespace, Name: policy.Origin.Name},
			}}
			select {
			case p.events <- changed:
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		token = response.JSON200.NextPageToken
		if token == "" {
			break
		}
	}
	p.cursor = highest
	return nil
}

// list asks for one page, bounded by requestTimeout.
func (p *Poller) list(ctx context.Context, params *odgv2.ListScanPoliciesParams) (*odgv2.ListScanPoliciesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return p.api.ListScanPoliciesWithResponse(ctx, params)
}
