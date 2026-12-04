// Package scanpolicy mirrors ScanPolicy objects into the Open Delivery Gear service,
// copies what the service found back into their status and publishes the findings in
// the cluster as OpenReports objects.
//
// The controller is a client of the /api/v2 contract and nothing more. It keeps no state
// of its own: what to scan is the object in the cluster, what was found is in the
// service, the status is a copy of counts and worst severities, and the reports are a
// copy of the open findings. Removing the object, the custom resource definition or the
// controller leaves the service and its data as they are; deleting an object only ends
// the scheduling of its scan policy, and takes the reports it owns with it.
//
// A [Reconciler] puts the policy whenever the object or what it references changes. A
// [Poller] asks the service which summaries changed and wakes the reconciler for those,
// so that no object is requeued on a timer. What the poller listed of a policy is handed
// to the reconciliation it wakes: a policy the service already stores as the object
// wants it is not put again. A [Reports], when the controller has one, writes the
// reports: those of a ScanPolicy in the reconciliation that sees a new summary
// revision, the one about the scanners with every poll.
//
// # What a ScanPolicy shows
//
// Ready is true when the service has resolved the spec of the object as it is now and
// every selected resource was scanned. Otherwise the reason of the Ready condition says
// why not:
//
//   - ScanPending: the service has not resolved the spec yet (also after a change of the
//     object or of the version it follows), has not yet summarised what the resolved
//     spec selects, or scans are queued or running.
//   - ScanFailed: resolving the resources failed, or the scan of a resource did, or a
//     resource cannot be scanned at all (the tenant may not read where its content is).
//   - Suspended: the object is suspended.
//   - ResourceIsNotAvailable, GetReferenceFailed: the referenced Component or Resource is
//     missing, not ready, or its status cannot be used. The service keeps scanning what
//     was put last.
//   - ScanServiceFailed: the service cannot be reached, does not know the controller
//     (401), does not let it change the policy (403) or fails (5xx). Retried with
//     backoff.
//   - ScanPolicyRejected, with the Stalled condition: the service refuses the policy for
//     what it says (400), or because the tenant may not read the repository (422
//     repository_not_allowed: the allow-list of the service configuration), or its id
//     is taken by another tenant or by another cluster with the same cluster id (409),
//     or the id is longer than the service accepts. Not retried: the object is
//     reconciled again when it, or what it references, changes.
//   - DeletionFailed: the object is being deleted and the service could not be told, or
//     its reports could not be deleted. Retried with backoff; the object stays until
//     both worked.
//
// The reports of an object that is being deleted hold it only in a cluster that serves
// openreports.io/v1alpha1 and does not answer for it: the server behind its APIService
// is away, or does not let the controller delete. The way out is the cluster's own, the
// one that also lets it finish the deletion of a namespace again: bring the server
// back, or remove the APIService. A cluster that does not serve the API, or no longer
// does, holds no object. The reports an object left behind that way are deleted when
// the cluster serves them again (see Reports), as are those of an object that was
// deleted while the cluster served the reports of another store.
//
// The condition ReportsPublished says whether the findings are in the cluster as
// reports, as of the summary revision status.reportsRevision. Ready does not depend on
// it. It is true (Published) when a reconciliation published the reports or found them
// in place, and stays so while nothing is known against it: reports that somebody
// deleted are missed within reportsCheckInterval and one poll interval, and written
// again (see Reports). Its reasons when it is false:
//
//   - OpenReportsNotInstalled: the cluster does not serve openreports.io/v1alpha1. The
//     reports are published when it does; nothing is retried until then.
//   - PublishFailed: the findings could not be read from the service, or the reports
//     not be written. Retried with backoff, and at once when the cluster answers for
//     the API again after it did not.
//
// It is unknown, with the reason Unverified, while the object would say Published
// about reports that nobody can vouch for: reports that were found to be gone, or not
// to be the ones that were published, from the moment that is found until they are
// written again; and reports that are due to be compared (the controller started, the
// cluster answered for the API again after it did not, or the reports changed their
// store) when the reconciliation that was to compare them could not ask the service.
// The comparison that follows makes it Published again, or PublishFailed. A comparison
// that finds every report in place leaves the condition as it is, and writes nothing.
//
// # Which policies belong to this cluster
//
// A policy is found by its id, <clusterID>.<namespace>.<name>. Two clusters configured
// with the same cluster id would overwrite and delete each other's policies; the origin
// of a policy therefore carries the UID of the kube-system namespace of the cluster
// that put it ([ClusterUID]), and the service refuses a put with another one. The
// controller deletes a policy only when the object records its id in its status, or
// when the stored origin is its own.
package scanpolicy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/util"
)

// The fields ScanPolicy objects are indexed by, to find the ones that reference a
// Component or a Resource that changed.
const (
	componentRefIndex = "spec.componentRef.name"
	resourceRefIndex  = "spec.resourceRef.name"
)

// maxPolicyIDLength is the length of the longest id of a scan policy the service
// accepts.
const maxPolicyIDLength = 253

// requestTimeout bounds one request to the service. The HTTP settings of the client may
// set no deadline at all, and a service that accepts a connection and never answers
// must not hold a worker of the controller for good.
const requestTimeout = 30 * time.Second

// Reconciler mirrors ScanPolicy objects into the Open Delivery Gear service.
type Reconciler struct {
	*ocm.BaseReconciler

	// API is the client of the service.
	API odgv2.ClientWithResponsesInterface
	// ClusterID is the stable name of this cluster. It is a part of the id and of the
	// tenant of every scan policy the controller puts.
	ClusterID string
	// ClusterUID tells this cluster from another one that is configured with the same
	// ClusterID: the UID of its kube-system namespace (see ClusterUID). It is put as a
	// part of the origin of every policy. Empty: the origin carries none, and the
	// controller takes every policy with its ClusterID for its own.
	ClusterUID string
	// Events are the ScanPolicy objects whose scan policy changed in the service, as a
	// Poller sends them. Without Events and without a Poller the controller only reacts
	// to changes in the cluster.
	Events <-chan event.GenericEvent
	// Poller, when set, is the poller of this controller: one that is added to the
	// same manager and whose Events wake this controller (they are used when Events is
	// not set). A reconciliation then waits for the first poll and uses what the poller
	// listed of the policy, so that a policy the service already stores as the object
	// wants it is not put again. That is what keeps a start of the controller, which
	// reconciles every object, from putting every policy.
	Poller *Poller
	// Reports, when set, publishes what the service found for a ScanPolicy as
	// OpenReports objects in its namespace. Without it no reports are written, and the
	// ones that are there stay as they are.
	Reports *Reports

	// timeout bounds one request to the service; 0 is requestTimeout.
	timeout time.Duration
	// forms is what the answers to puts taught about how the service stores the
	// repository specifications that were sent.
	forms repositoryForms
}

var _ ocm.Reconciler = (*Reconciler)(nil)

func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, concurrency int) error {
	indexes := map[string]func(*v1alpha1.ScanPolicy) *string{
		componentRefIndex: func(policy *v1alpha1.ScanPolicy) *string {
			if policy.Spec.ComponentRef == nil {
				return nil
			}
			return &policy.Spec.ComponentRef.Name
		},
		resourceRefIndex: func(policy *v1alpha1.ScanPolicy) *string {
			if policy.Spec.ResourceRef == nil {
				return nil
			}
			return &policy.Spec.ResourceRef.Name
		},
	}
	for field, referenced := range indexes {
		if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.ScanPolicy{}, field, func(obj client.Object) []string {
			policy, ok := obj.(*v1alpha1.ScanPolicy)
			if !ok {
				return nil
			}
			if name := referenced(policy); name != nil {
				return []string{*name}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("failed setting index field %s: %w", field, err)
		}
	}

	// referencing maps a Component or a Resource to the ScanPolicy objects of its
	// namespace that reference it.
	referencing := func(field string) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			list := &v1alpha1.ScanPolicyList{}
			if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{field: obj.GetName()}); err != nil {
				log.FromContext(ctx).Error(err, "failed to list the scan policies referencing an object", "name", obj.GetName(), "namespace", obj.GetNamespace())
				return nil
			}
			requests := make([]reconcile.Request, 0, len(list.Items))
			for _, policy := range list.Items {
				requests = append(requests, reconcile.Request{
					NamespacedName: k8stypes.NamespacedName{Namespace: policy.GetNamespace(), Name: policy.GetName()},
				})
			}
			return requests
		})
	}

	events := r.Events
	if r.Poller != nil {
		// From here on every reconciliation waits for the first poll and takes what it
		// listed: the poller need not wake the controller for what that poll lists.
		r.Poller.handOver()
		if events == nil {
			events = r.Poller.Events()
		}
	}

	build := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ScanPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.Component{}, referencing(componentRefIndex), builder.WithPredicates(ocm.ComponentInfoChangedPredicate{})).
		Watches(&v1alpha1.Resource{}, referencing(resourceRefIndex), builder.WithPredicates(ocm.ResourceInfoChangedPredicate{})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			RateLimiter:             r.RateLimit.Limiter(),
		})
	if events != nil {
		build = build.WatchesRawSource(source.Channel(events, &handler.EnqueueRequestForObject{}))
	}
	return build.Complete(r)
}

// ClusterUID returns what tells a cluster from every other one, whatever cluster id it
// is configured with: the UID of its kube-system namespace. It is read once, when the
// controller starts.
func ClusterUID(ctx context.Context, reader client.Reader) (string, error) {
	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: metav1.NamespaceSystem}, namespace); err != nil {
		return "", fmt.Errorf("failed to read the UID of namespace %s: %w", metav1.NamespaceSystem, err)
	}
	if namespace.GetUID() == "" {
		return "", fmt.Errorf("namespace %s has no UID", metav1.NamespaceSystem)
	}
	return string(namespace.GetUID()), nil
}

// The namespace kube-system is read for its UID alone (see ClusterUID). The reports
// are those of the OpenReports API, which the cluster serves from custom resource
// definitions or from an aggregated server; they are read from the cluster itself and
// never watched.
//
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,resourceNames=kube-system,verbs=get
// +kubebuilder:rbac:groups=openreports.io,resources=reports;clusterreports,verbs=get;list;watch;create;update;patch;delete

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	id := odgv2.PolicyID(r.ClusterID, req.Namespace, req.Name)

	policy := &v1alpha1.ScanPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		if apierrors.IsNotFound(err) {
			// What the poller listed of the policy of an object that is gone is taken
			// by no reconciliation, and its reports are nobody's to miss.
			r.forget(id)
			if r.Reports != nil {
				r.Reports.forget(req.NamespacedName)
			}

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	// old is what the status is compared with and patched against when the
	// reconciliation ends, and whenever the status is written before that.
	old := policy.DeepCopy()
	// reportsDecided says that the reconciliation got as far as the reports of the
	// object, and said about them what is to be said.
	reportsDecided := false
	defer func() {
		if !reportsDecided {
			r.doubtReports(ctx, policy)
		}
		if patchErr := r.patchStatus(ctx, policy, old); patchErr != nil {
			// A status that was not written is written by the next attempt, also the
			// status of an error that would not be retried by itself: the error the
			// reconciliation ended with is only told, so that it does not make this
			// one terminal.
			if err != nil {
				patchErr = fmt.Errorf("%w (the reconciliation ended with: %s)", patchErr, err.Error())
			}
			err = patchErr
		}
	}()

	if !policy.GetDeletionTimestamp().IsZero() {
		if !controllerutil.ContainsFinalizer(policy, v1alpha1.ScanPolicyFinalizer) {
			return ctrl.Result{}, nil
		}
		logger.Info("scan policy object is marked for deletion, deleting its scan policy", "policy", id)
		if err := r.release(ctx, policy, id); err != nil {
			setNotReady(policy, v1alpha1.DeletionFailedReason, err.Error())

			return ctrl.Result{}, err
		}
		// The reports go with the object. That they could not be deleted holds the
		// object like a service that cannot be told, and only in a cluster that serves
		// their API and does not answer for it (see Reports.remove): what serves
		// reports and is away holds the deletion of the namespace anyway.
		if r.Reports != nil {
			deleted, err := r.Reports.remove(ctx, policy)
			if err != nil {
				err = fmt.Errorf("failed to delete the reports of scan policy %s: %w", id, err)
				setNotReady(policy, v1alpha1.DeletionFailedReason, err.Error())

				return ctrl.Result{}, err
			}
			if deleted > 0 {
				logger.Info("deleted the reports of the scan policy", "policy", id, "reports", deleted)
			}
		}
		r.forget(id)
		controllerutil.RemoveFinalizer(policy, v1alpha1.ScanPolicyFinalizer)
		if err := r.Patch(ctx, policy, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); client.IgnoreNotFound(err) != nil {
			// The object as it is in the cluster still has the finalizer.
			controllerutil.AddFinalizer(policy, v1alpha1.ScanPolicyFinalizer)

			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
		}
		// The object is gone with its last finalizer: there is no status left to patch.
		old = policy.DeepCopy()

		return ctrl.Result{}, nil
	}

	if controllerutil.AddFinalizer(policy, v1alpha1.ScanPolicyFinalizer) {
		if err := r.Patch(ctx, policy, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
			controllerutil.RemoveFinalizer(policy, v1alpha1.ScanPolicyFinalizer)

			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err)
		}
		// The reconciliation goes on with the object as the cluster returned it.
		old = policy.DeepCopy()
	}

	// The custom resource definition bounds the name so that this cannot happen; an
	// object that was stored before it did is told so, and the service is not asked.
	if len(id) > maxPolicyIDLength {
		err := fmt.Errorf("the id of the scan policy, %s, has %d characters and the service accepts %d: "+
			"the object needs a shorter name", id, len(id), maxPolicyIDLength)
		setStalled(policy, v1alpha1.ScanPolicyRejectedReason, err.Error())

		return ctrl.Result{}, reconcile.TerminalError(err)
	}

	spec, scope, reason, err := r.desiredSpec(ctx, policy)
	if err != nil {
		setNotReady(policy, reason, err.Error())

		// The error makes controller-runtime retry with backoff: a watch event of the
		// referenced object can be missed, and there is no other requeue.
		return ctrl.Result{}, err
	}

	remote, err := r.mirror(ctx, id, &odgv2.PutScanPolicyRequest{
		Tenant: odgv2.Tenant(r.ClusterID, policy.GetNamespace()),
		Origin: odgv2.Origin{Cluster: r.ClusterID, ClusterUID: r.ClusterUID, Namespace: policy.GetNamespace(), Name: policy.GetName()},
		Spec:   spec,
	})
	switch {
	case err != nil && ctx.Err() != nil:
		// The controller is stopping: nothing is known, and nothing is said.
		return ctrl.Result{}, err
	case rejected(err):
		// The same request would be refused again: the object is reconciled when it,
		// or what it references, changes.
		err = fmt.Errorf("failed to put scan policy %s: %w", id, err)
		setStalled(policy, v1alpha1.ScanPolicyRejectedReason, err.Error())

		return ctrl.Result{}, reconcile.TerminalError(err)
	case err != nil:
		err = fmt.Errorf("failed to put scan policy %s: %w", id, err)
		setNotReady(policy, v1alpha1.ScanServiceFailedReason, err.Error())

		return ctrl.Result{}, err
	}

	// An object that was mirrored under another id (the cluster id of the controller
	// was changed) leaves the policy with the old id behind. It is deleted once the
	// policy with the new id is stored; until that worked, the status keeps the old id.
	if previous := policy.Status.PolicyID; previous != "" && previous != id {
		logger.Info("the id of the scan policy changed, deleting the scan policy with the old id", "policy", id, "previous", previous)
		if err := r.deletePolicy(ctx, previous); err != nil {
			err = fmt.Errorf("the scan policy is %s now: %w", id, err)
			setNotReady(policy, v1alpha1.ScanServiceFailedReason, err.Error())

			return ctrl.Result{}, err
		}
	}

	// There is no requeue: when the summary changes, the poller says so.
	applyPolicy(policy, remote)

	// The reports follow the summary. That they could not be written says nothing
	// about the scans: the error has the reconciliation repeated, and Ready stays what
	// the summary says. What the object says by now is written at once when its reports
	// turn out to be gone: the publication that brings them back can take its time.
	reportsDecided = true
	flush := func(ctx context.Context) error {
		if err := r.patchStatus(ctx, policy, old); err != nil {
			return err
		}
		old = policy.DeepCopy()
		return nil
	}
	if err := r.publishReports(ctx, policy, remote, scope, flush); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// patchStatus ends a reconciliation: it writes the status, but only when it differs
// from the one the object was read with, and then emits the event of a changed Ready
// reason. The event comes after the write, so that a write that has to be repeated does
// not repeat the event.
func (r *Reconciler) patchStatus(ctx context.Context, policy, old *v1alpha1.ScanPolicy) error {
	if equality.Semantic.DeepEqual(policy.Status, old.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, policy, client.MergeFrom(old)); err != nil {
		// An object that is gone has no status; the next reconciliation finds that out.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to patch status: %w", err)
	}
	recordTransition(r.EventRecorder, policy, old)
	return nil
}

// desiredSpec returns what the service is to scan for the object, and the UID of the
// Component or Resource object it refers to. On failure it also returns the reason the
// object is not ready with.
func (r *Reconciler) desiredSpec(ctx context.Context, policy *v1alpha1.ScanPolicy) (odgv2.ScanPolicySpec, k8stypes.UID, string, error) {
	var (
		spec  odgv2.ScanPolicySpec
		scope k8stypes.UID
		err   error
	)
	switch {
	case policy.Spec.ComponentRef != nil:
		key := client.ObjectKey{Namespace: policy.GetNamespace(), Name: policy.Spec.ComponentRef.Name}
		component, getErr := util.GetReadyObject[v1alpha1.Component, *v1alpha1.Component](ctx, r.Client, key)
		if getErr != nil {
			return spec, "", v1alpha1.ResourceIsNotAvailable, fmt.Errorf("failed to get ready component: %w", getErr)
		}
		scope = component.GetUID()
		spec, err = specForComponent(&policy.Spec, &component.Status.Component)
		if err != nil {
			err = fmt.Errorf("component %s: %w", key.Name, err)
		}
	case policy.Spec.ResourceRef != nil:
		key := client.ObjectKey{Namespace: policy.GetNamespace(), Name: policy.Spec.ResourceRef.Name}
		resource, getErr := util.GetReadyObject[v1alpha1.Resource, *v1alpha1.Resource](ctx, r.Client, key)
		if getErr != nil {
			return spec, "", v1alpha1.ResourceIsNotAvailable, fmt.Errorf("failed to get ready resource: %w", getErr)
		}
		scope = resource.GetUID()
		spec, err = specForResource(&policy.Spec, resource.Status.Component, resource.Status.Resource)
		if err != nil {
			err = fmt.Errorf("resource %s: %w", key.Name, err)
		}
	default:
		// The custom resource definition refuses such an object.
		err = errors.New("neither componentRef nor resourceRef is set")
	}
	if err != nil {
		return spec, "", v1alpha1.GetReferenceFailedReason, err
	}
	return spec, scope, "", nil
}

// mirror makes the service store the policy as the request says and returns it as the
// service stores it.
//
// What the poller listed of the policy since the last reconciliation is used first:
// when the service already stores what the request says and has expanded it, nothing is
// put. In every other case the policy is put, which also returns its latest state.
//
// The repository specification is sent as the Repository object spells it and stored by
// the service in the form it gives it. The answer to a put shows that form, and it is
// remembered, so that the listed policy is compared with what the service is known to
// make of the request.
func (r *Reconciler) mirror(ctx context.Context, id string, request *odgv2.PutScanPolicyRequest) (*odgv2.ScanPolicy, error) {
	if r.Poller != nil {
		listed, err := r.Poller.take(ctx, id)
		if err != nil {
			return nil, err
		}
		if listed != nil {
			wanted := *request
			wanted.Spec.Repository = r.forms.asStored(id, request.Spec.Repository)
			if upToDate(listed, &wanted) {
				return listed, nil
			}
		}
	}

	// Whatever comes of the put, what a poll that has started by now lists of the
	// policy may be older than it.
	if r.Poller != nil {
		defer r.Poller.wasPut(id)
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.timeout, requestTimeout))
	defer cancel()
	response, err := r.API.PutScanPolicyWithResponse(ctx, id, *request)
	if err == nil && response.JSON200 == nil {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		return nil, err
	}
	r.forms.remember(id, request.Spec.Repository, response.JSON200.Spec.Repository)
	return response.JSON200, nil
}

// upToDate reports whether a policy as the service stores it is what a put of the
// request would leave behind, and its spec was expanded: a put would change nothing and
// return nothing newer.
func upToDate(stored *odgv2.ScanPolicy, request *odgv2.PutScanPolicyRequest) bool {
	return stored.DeletedAt == nil &&
		stored.Tenant == request.Tenant &&
		stored.Origin == request.Origin &&
		stored.ExpandedGeneration >= stored.Generation &&
		sameSpec(&request.Spec, &stored.Spec)
}

// rejected reports whether the error is an answer of the service that refuses the
// request for what it says, so that the same request would be refused again: it is
// invalid (400, 422) or conflicts with what is stored (409). An answer that is about
// who asks (401, 403), a failure of the service (5xx) and an answer that never came
// are not: those requests are repeated.
func rejected(err error) bool {
	var answered *ResponseError
	if !errors.As(err, &answered) {
		return false
	}
	switch answered.Status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// forget drops what the poller listed of a policy, and what was learned about it.
func (r *Reconciler) forget(id string) {
	r.forms.forget(id)
	if r.Poller != nil {
		r.Poller.forget(id)
	}
}

// release deletes what the object left in the service: the policy whose id its status
// records, and the policy with the id the object has now when that is another one or
// none is recorded. The second was never confirmed to be the object's own (a put may
// have succeeded without the status being written, or may have been refused because
// the id belongs to another cluster), so it is deleted only when its origin says so.
func (r *Reconciler) release(ctx context.Context, policy *v1alpha1.ScanPolicy, id string) error {
	recorded := policy.Status.PolicyID
	if recorded != "" {
		if err := r.deletePolicy(ctx, recorded); err != nil {
			return err
		}
	}
	if recorded == id || len(id) > maxPolicyIDLength {
		return nil
	}

	stored, err := r.getPolicy(ctx, id)
	if err != nil {
		return err
	}
	if stored == nil || stored.DeletedAt != nil || !r.owns(stored, policy) {
		return nil
	}
	return r.deletePolicy(ctx, id)
}

// owns reports whether a stored policy is the mirror of the object in this cluster.
func (r *Reconciler) owns(stored *odgv2.ScanPolicy, policy *v1alpha1.ScanPolicy) bool {
	origin := stored.Origin
	return origin.Cluster == r.ClusterID &&
		origin.Namespace == policy.GetNamespace() &&
		origin.Name == policy.GetName() &&
		(origin.ClusterUID == "" || r.ClusterUID == "" || origin.ClusterUID == r.ClusterUID)
}

// getPolicy returns the policy as the service stores it, nil when it knows none.
func (r *Reconciler) getPolicy(ctx context.Context, id string) (*odgv2.ScanPolicy, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.timeout, requestTimeout))
	defer cancel()
	response, err := r.API.GetScanPolicyWithResponse(ctx, id)
	switch {
	case err != nil:
	case response.StatusCode() == http.StatusNotFound:
		return nil, nil
	case response.JSON200 == nil:
		err = responseError(response.StatusCode(), response.Body)
	default:
		return response.JSON200, nil
	}
	return nil, fmt.Errorf("failed to get scan policy %s: %w", id, err)
}

// deletePolicy deletes the scan policy in the service. A policy the service does not
// know is as good as deleted.
func (r *Reconciler) deletePolicy(ctx context.Context, id string) error {
	return deletePolicy(ctx, r.API, id, cmp.Or(r.timeout, requestTimeout))
}

// deletePolicy deletes a scan policy, bounded by the timeout.
func deletePolicy(ctx context.Context, api odgv2.ClientWithResponsesInterface, id string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := api.DeleteScanPolicyWithResponse(ctx, id)
	if err == nil && response.StatusCode() != http.StatusNoContent && response.StatusCode() != http.StatusNotFound {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		return fmt.Errorf("failed to delete scan policy %s: %w", id, err)
	}
	return nil
}

// ResponseError is an answer of the service that is not the one a request was sent for.
type ResponseError struct {
	// Status is the HTTP status of the answer.
	Status int
	// Code and Message are those of the error the service answered with; empty when
	// the answer was not an error of the contract (an answer of a proxy, for example).
	Code    odgv2.ErrorCode
	Message string
}

func (e *ResponseError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the service answered %d %s", e.Status, http.StatusText(e.Status))
	}
	return fmt.Sprintf("the service answered %d %s: %s", e.Status, e.Code, e.Message)
}

// responseError returns the error for an answer with an unexpected status.
func responseError(statusCode int, body []byte) error {
	result := &ResponseError{Status: statusCode}
	var answer odgv2.Error
	if err := json.Unmarshal(body, &answer); err == nil {
		result.Code, result.Message = answer.Error.Code, answer.Error.Message
	}
	return result
}
