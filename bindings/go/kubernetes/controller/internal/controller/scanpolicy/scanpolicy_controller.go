// Package scanpolicy mirrors ScanPolicy objects into the Open Delivery Gear service and
// copies what the service found back into their status.
//
// The controller is a client of the /api/v2 contract and nothing more. It keeps no state
// of its own: what to scan is the object in the cluster, what was found is in the
// service, and the status is a copy of counts and worst severities. Removing the object,
// the custom resource definition or the controller leaves the service and its data as
// they are; deleting an object only ends the scheduling of its scan policy.
//
// A [Reconciler] puts the policy whenever the object or what it references changes. A
// [Poller] asks the service which summaries changed and wakes the reconciler for those,
// so that no object is requeued on a timer.
package scanpolicy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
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
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/util"
)

// The fields ScanPolicy objects are indexed by, to find the ones that reference a
// Component or a Resource that changed.
const (
	componentRefIndex = "spec.componentRef.name"
	resourceRefIndex  = "spec.resourceRef.name"
)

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
	// Events are the ScanPolicy objects whose scan policy changed in the service, as a
	// Poller sends them. Without it the controller only reacts to changes in the cluster.
	Events <-chan event.GenericEvent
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

	build := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ScanPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.Component{}, referencing(componentRefIndex), builder.WithPredicates(ocm.ComponentInfoChangedPredicate{})).
		Watches(&v1alpha1.Resource{}, referencing(resourceRefIndex), builder.WithPredicates(resourceInfoChangedPredicate{})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			RateLimiter:             r.RateLimit.Limiter(),
		})
	if r.Events != nil {
		build = build.WatchesRawSource(source.Channel(r.Events, &handler.EnqueueRequestForObject{}))
	}
	return build.Complete(r)
}

// resourceInfoChangedPredicate lets Resource updates through only when what a scan
// policy is built from changed: the resource and component version the Resource
// resolved to, its readiness, or that it is being deleted.
type resourceInfoChangedPredicate struct {
	predicate.Funcs
}

func (resourceInfoChangedPredicate) Update(e event.UpdateEvent) bool {
	before, ok := e.ObjectOld.(*v1alpha1.Resource)
	if !ok {
		return true
	}
	after, ok := e.ObjectNew.(*v1alpha1.Resource)
	if !ok {
		return true
	}
	return !reflect.DeepEqual(before.Status.Component, after.Status.Component) ||
		!reflect.DeepEqual(before.Status.Resource, after.Status.Resource) ||
		apimeta.IsStatusConditionTrue(before.GetConditions(), v1alpha1.ReadyCondition) != apimeta.IsStatusConditionTrue(after.GetConditions(), v1alpha1.ReadyCondition) ||
		before.GetDeletionTimestamp().IsZero() != after.GetDeletionTimestamp().IsZero()
}

// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=scanpolicies/finalizers,verbs=update

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx)

	policy := &v1alpha1.ScanPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	id := PolicyID(r.ClusterID, policy.GetNamespace(), policy.GetName())

	// old is what the status is compared with and patched against when the
	// reconciliation ends.
	old := policy.DeepCopy()
	defer func() {
		err = errors.Join(err, r.patchStatus(ctx, policy, old))
	}()

	if !policy.GetDeletionTimestamp().IsZero() {
		if !controllerutil.ContainsFinalizer(policy, v1alpha1.ScanPolicyFinalizer) {
			return ctrl.Result{}, nil
		}
		logger.Info("scan policy object is marked for deletion, deleting its scan policy", "policy", id)
		if err := r.deletePolicy(ctx, id); err != nil {
			markNotReady(policy, v1alpha1.DeletionFailedReason, err.Error())

			return ctrl.Result{}, err
		}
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

	spec, reason, err := r.desiredSpec(ctx, policy)
	if err != nil {
		markNotReady(policy, reason, err.Error())

		// The error makes controller-runtime retry with backoff: a watch event of the
		// referenced object can be missed, and there is no other requeue.
		return ctrl.Result{}, err
	}

	response, err := r.putPolicy(ctx, id, odgv2.PutScanPolicyRequest{
		Tenant: Tenant(r.ClusterID, policy.GetNamespace()),
		Origin: odgv2.Origin{Cluster: r.ClusterID, Namespace: policy.GetNamespace(), Name: policy.GetName()},
		Spec:   spec,
	})
	if err == nil && response.JSON200 == nil {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		err = fmt.Errorf("failed to put scan policy %s: %w", id, err)
		markNotReady(policy, v1alpha1.ScanServiceFailedReason, err.Error())

		return ctrl.Result{}, err
	}

	// There is no requeue: when the summary changes, the poller says so.
	applyPolicy(policy, response.JSON200)

	return ctrl.Result{}, nil
}

// patchStatus ends a reconciliation: it records the generation a Ready object was
// reconciled for and writes the status, but only when it differs from the one the object
// was read with, and then emits the event of a changed Ready reason. The event comes
// after the write, so that a write that has to be repeated does not repeat the event.
func (r *Reconciler) patchStatus(ctx context.Context, policy, old *v1alpha1.ScanPolicy) error {
	if status.IsReady(policy) {
		policy.SetObservedGeneration(policy.GetGeneration())
	}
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

// desiredSpec returns what the service is to scan for the object. On failure it also
// returns the reason the object is not ready with.
func (r *Reconciler) desiredSpec(ctx context.Context, policy *v1alpha1.ScanPolicy) (odgv2.ScanPolicySpec, string, error) {
	var (
		spec odgv2.ScanPolicySpec
		err  error
	)
	switch {
	case policy.Spec.ComponentRef != nil:
		key := client.ObjectKey{Namespace: policy.GetNamespace(), Name: policy.Spec.ComponentRef.Name}
		component, getErr := util.GetReadyObject[v1alpha1.Component, *v1alpha1.Component](ctx, r.Client, key)
		if getErr != nil {
			return spec, v1alpha1.ResourceIsNotAvailable, fmt.Errorf("failed to get ready component: %w", getErr)
		}
		spec, err = specForComponent(&policy.Spec, &component.Status.Component)
		if err != nil {
			err = fmt.Errorf("component %s: %w", key.Name, err)
		}
	case policy.Spec.ResourceRef != nil:
		key := client.ObjectKey{Namespace: policy.GetNamespace(), Name: policy.Spec.ResourceRef.Name}
		resource, getErr := util.GetReadyObject[v1alpha1.Resource, *v1alpha1.Resource](ctx, r.Client, key)
		if getErr != nil {
			return spec, v1alpha1.ResourceIsNotAvailable, fmt.Errorf("failed to get ready resource: %w", getErr)
		}
		spec, err = specForResource(&policy.Spec, resource.Status.Component, resource.Status.Resource)
		if err != nil {
			err = fmt.Errorf("resource %s: %w", key.Name, err)
		}
	default:
		// The custom resource definition refuses such an object.
		err = errors.New("neither componentRef nor resourceRef is set")
	}
	if err != nil {
		return spec, v1alpha1.GetReferenceFailedReason, err
	}
	return spec, "", nil
}

// putPolicy puts the scan policy, bounded by requestTimeout.
func (r *Reconciler) putPolicy(ctx context.Context, id string, request odgv2.PutScanPolicyRequest) (*odgv2.PutScanPolicyResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return r.API.PutScanPolicyWithResponse(ctx, id, request)
}

// deletePolicy deletes the scan policy in the service. A policy the service does not
// know is as good as deleted.
func (r *Reconciler) deletePolicy(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	response, err := r.API.DeleteScanPolicyWithResponse(ctx, id)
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
