package deployer

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	deliveryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/applyset"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer/cache"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer/dynamic"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/event"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/util"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/pkg/configuration"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// resourceWatchFinalizer is the finalizer used to ensure that the resource watch is removed when the deployer is deleted.
	// It is used by the dynamic informer manager to unregister watches for resources that are referenced by the deployer.
	resourceWatchFinalizer = "delivery.ocm.software/watch"

	// applySetPruneFinalizer is the finalizer used to ensure that the ApplySet is pruned when the deployer is deleted.
	applySetPruneFinalizer = "delivery.ocm.software/applyset-prune"

	// deployerManager is the managed-by label value of objects deployed by a Deployer.
	deployerManager = "deployer.delivery.ocm.software"

	// namespacedDeployerManager is the managed-by label value of objects deployed by a NamespacedDeployer.
	// Its own value keeps each kind's informers from caching the other kind's objects.
	namespacedDeployerManager = "namespaceddeployer.delivery.ocm.software"
)

var ErrComponentVersionDrift = errors.New("component version drift: resource status has not yet caught up with component")

// Reconciler reconciles a Deployer or, if Namespaced is set, a NamespacedDeployer object.
type Reconciler struct {
	*ocm.BaseReconciler

	// Namespaced selects NamespacedDeployer as the reconciled kind. A NamespacedDeployer applies and prunes by
	// impersonating its service account, or the default service account of its namespace if it names none.
	Namespaced bool

	// Authorizer reviews the OCM configuration a NamespacedDeployer reads and the objects it watches for drift against
	// its service account. A Deployer is cluster-scoped, has no service account and needs none.
	Authorizer *serviceaccount.Authorizer

	// apiReader reads service accounts uncached to avoid a cluster-wide informer for them.
	apiReader client.Reader
	// memberLookup is the drift detection cache, which holds every object a deployer of this kind applied. Conflict
	// detection skips the read of an object it shows as the deployer's own.
	memberLookup applyset.MemberLookup
	// restConfig is the base config impersonated clients are derived from.
	restConfig *rest.Config

	// resourceWatchChannel is used to register watches for resources that are referenced by the deployer.
	// It is used by the dynamic informer manager to register watches for resources deployed.
	// stopResourceWatchChannel is used to unregister watches for resources that are referenced by the deployer.
	// It is used by the dynamic informer manager to unregister watches when "undeploying" a resource.
	resourceWatchChannel, stopResourceWatchChannel chan dynamic.Event
	// joinResourceWatch joins a running resource watch and reports whether it has synced.
	joinResourceWatch func(parent, obj client.Object) bool
	// resourceWatchIsStopped is used to check if a resource watch is stopped.
	resourceWatchIsStopped func(parent, obj client.Object) bool
	// resourceWatches is used to track the deployed objects and their resource watches.
	// this is used to ensure that the resource watches are removed when the deployer is deleted.
	// Note that technically we also store tracked objects in the status, but to stay idempotent
	// we use a tracker so as to only write to the status, and not read from it.
	resourceWatches func(parent client.Object) []client.Object
	// resourceRESTMapper is the RESTMapper that can be used to introspect resource mappings for dynamic resources
	resourceRESTMapper meta.RESTMapper

	DownloadCache cache.DigestObjectCache[string, []*unstructured.Unstructured]
	Resolver      *resolution.Resolver

	// MaxResourceSizeBytes is the maximum size in bytes a downloaded resource blob may contain.
	// 0 disables the limit.
	MaxResourceSizeBytes int64
}

var _ ocm.Reconciler = (*Reconciler)(nil)

// +kubebuilder:rbac:groups=delivery.ocm.software,resources=deployers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=deployers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=deployers/finalizers,verbs=update
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=namespaceddeployers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=namespaceddeployers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=namespaceddeployers/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, concurrency int) error {
	if r.Namespaced && r.Authorizer == nil {
		return errors.New("an authorizer is required for the NamespacedDeployer")
	}

	informerManager, err := r.setupDynamicResourceWatcherWithManager(mgr)
	if err != nil {
		return err
	}

	r.apiReader = mgr.GetAPIReader()
	r.restConfig = mgr.GetConfig()
	r.memberLookup = informerManager

	// Build index for deployers that reference a resource to get notified about resource changes.
	const fieldName = ".spec.resourceRef"
	if err := mgr.GetFieldIndexer().IndexField(
		ctx,
		r.newObject(),
		fieldName,
		func(obj client.Object) []string {
			deployer, ok := obj.(deliveryv1alpha1.DeployerObject)
			if !ok {
				return nil
			}

			return []string{fmt.Sprintf(
				"%s/%s",
				deployer.GetResourceRef().Namespace,
				deployer.GetResourceRef().Name,
			)}
		},
	); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(r.newObject(), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(informerManager.Source()).
		// Watch for events from OCM resources that are referenced by the deployer
		Watches(
			&deliveryv1alpha1.Resource{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				resource, ok := obj.(*deliveryv1alpha1.Resource)
				if !ok {
					return []reconcile.Request{}
				}

				// Get list of deployers that reference the resource
				list := r.newList()
				if err := r.List(
					ctx,
					list,
					client.MatchingFields{fieldName: client.ObjectKeyFromObject(resource).String()},
				); err != nil {
					return []reconcile.Request{}
				}

				// For every deployer that references the resource create a reconciliation request for that deployer
				var requests []reconcile.Request
				if err := meta.EachListItem(list, func(obj k8sruntime.Object) error {
					deployer, ok := obj.(client.Object)
					if !ok {
						return nil
					}
					requests = append(requests, reconcile.Request{
						NamespacedName: client.ObjectKeyFromObject(deployer),
					})

					return nil
				}); err != nil {
					return []reconcile.Request{}
				}

				return requests
			})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			RateLimiter:             r.RateLimit.Limiter(),
		}).
		Complete(r)
}

func (r *Reconciler) setupDynamicResourceWatcherWithManager(mgr ctrl.Manager) (*dynamic.InformerManager, error) {
	// only register watches for resources that are managed by the deployer controller
	sel, err := labels.Parse(fmt.Sprintf("%s=%s", managedByLabel, r.managedBy()))
	if err != nil {
		return nil, fmt.Errorf("failed to parse label selector: %w", err)
	}

	const channelBufferSize = 10

	// For Registering and Unregistering watches, we use a dynamic informer manager.
	// To buffer pending registrations and unregistrations, we use channels.
	informerManager, err := dynamic.NewInformerManager(&dynamic.Options{
		Config:                      mgr.GetConfig(),
		HTTPClient:                  mgr.GetHTTPClient(),
		RESTMapper:                  mgr.GetRESTMapper(),
		Handler:                     r.childEventHandler(mgr),
		DefaultLabelSelector:        sel,
		Workers:                     runtime.NumCPU(),
		RegisterChannelBufferSize:   channelBufferSize,
		UnregisterChannelBufferSize: channelBufferSize,
		MetricsLabel:                r.metricsLabel(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic informer deployerManager: %w", err)
	}

	// this channel is used to register watches for resources that are referenced by the deployer.
	r.resourceWatchChannel = informerManager.RegisterChannel()
	// this channel is used to unregister watches for resources that are referenced by the deployer.
	r.stopResourceWatchChannel = informerManager.UnregisterChannel()
	r.joinResourceWatch = informerManager.JoinIfActive
	// The resourceWatchIsStopped function is used to check if a resource watch is stopped. useful for cleanup purposes.
	r.resourceWatchIsStopped = informerManager.IsStopped
	r.resourceWatches = informerManager.ActiveForParent
	r.resourceRESTMapper = informerManager.RESTMapper()
	// Add the dynamic informer deployerManager to the controller deployerManager. This will make the dynamic informer deployerManager start
	// its registration and unregistration workers once the controller deployerManager is started.
	if err := mgr.Add(informerManager); err != nil {
		return nil, fmt.Errorf("failed to add dynamic informer deployerManager to controller deployerManager: %w", err)
	}

	return informerManager, nil
}

// Untrack removes the deployer from the tracked objects and stops the resource watch if it is still running.
// It also removes the finalizer from the deployer if there are no more tracked objects.
// Untrack sends stop events for all active resource watches on the deployer.
// Returns true if all watches are already stopped, false if stop events were
// sent and another reconcile is needed to verify completion.
func (r *Reconciler) Untrack(ctx context.Context, deployer deliveryv1alpha1.DeployerObject) (bool, error) {
	logger := log.FromContext(ctx)
	var atLeastOneResourceNeededStopWatch bool
	for _, obj := range r.resourceWatches(deployer) {
		if !r.resourceWatchIsStopped(deployer, obj) {
			logger.Info("unregistering resource watch for deployer", "name", deployer.GetName())
			select {
			case r.stopResourceWatchChannel <- watchEvent(deployer, obj):
			case <-ctx.Done():
				return false, fmt.Errorf("context canceled while unregistering resource watch for deployer %s: %w", deployer.GetName(), ctx.Err())
			}
			atLeastOneResourceNeededStopWatch = true
		}
	}
	if atLeastOneResourceNeededStopWatch {
		return false, nil
	}

	return true, nil
}

// pruneWithApplySet prunes all resources managed by the deployer's ApplySet.
// Returns true if pruning is complete (nothing left to prune), false if resources
// are still being pruned and another reconcile is needed.
func (r *Reconciler) pruneWithApplySet(ctx context.Context, deployer deliveryv1alpha1.DeployerObject) (bool, error) {
	logger := log.FromContext(ctx).WithValues("deployer", deployer.GetName(), "namespace", deployer.GetNamespace())

	// The projection only reads the parent's annotations, so it does not depend on the apply client.
	metadata, err := r.createApplySet(r.GetClient(), r.apiReader, deployer, logger).Project(nil)
	if err != nil {
		return false, fmt.Errorf("failed to project ApplySet: %w", err)
	}

	applyClient, applyReader, err := r.applyClient(ctx, deployer)
	if err != nil {
		if r.Namespaced && apierrors.IsNotFound(err) {
			if blocked, blockErr := r.blocksOrphanWithoutServiceAccount(ctx, deployer, err); blocked {
				return false, blockErr
			}
			// Either the entire namespace or the bootstrapping objects are being deleted
			// so orphan everything and let the deletion happen.
			r.orphanOnDeletion(ctx, deployer, metadata, err)
			return true, nil
		}
		reason := fmt.Sprintf("the controller cannot read service account %s", serviceaccount.NameOrDefault(deployer))
		if !r.blocksDeletion(ctx, deployer, metadata, reason, err) {
			return true, nil
		}
		return false, err
	}

	if deployer.GetDeletionPolicy() == deliveryv1alpha1.DeletionPolicyOrphan {
		if err := r.releaseOnDeletion(ctx, applyClient, deployer, metadata); err != nil {
			return false, fmt.Errorf("failed to release ApplySet: %w", err)
		}
		return true, nil
	}

	set := r.createApplySet(applyClient, applyReader, deployer, logger)

	logger.Info("pruning ApplySet", "scope", metadata.PruneScope())
	result, err := set.Prune(ctx, applyset.PruneOptions{
		KeepUIDs:          nil,
		Scope:             metadata.PruneScope(),
		Concurrency:       runtime.NumCPU(),
		PropagationPolicy: propagationPolicy(deployer),
	})
	if err != nil {
		reason := fmt.Sprintf("service account %s cannot prune", serviceaccount.NameOrDefault(deployer))
		if !r.blocksDeletion(ctx, deployer, metadata, reason, err) {
			return true, nil
		}
		return false, fmt.Errorf("failed to prune ApplySet: %w", err)
	}

	logger.Info("ApplySet prune operation complete", "pruned", len(result.Pruned))

	if result.HasPruned() {
		logger.Info("resources still being pruned, waiting for them to be fully removed")
		return false, nil
	}

	return true, nil
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("starting reconciliation")

	deployer := r.newObject()
	if err := r.Get(ctx, req.NamespacedName, deployer); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	old, ok := deployer.DeepCopyObject().(deliveryv1alpha1.DeployerObject)
	if !ok {
		return ctrl.Result{}, fmt.Errorf("unexpected type %T after deep copy", deployer)
	}
	defer func(ctx context.Context) {
		status.UpdateBeforePatch(deployer, r.EventRecorder, 0, err)
		if !equality.Semantic.DeepEqual(deployer.GetDeployerStatus(), old.GetDeployerStatus()) {
			// Removing the last finalizer deletes the object before the status can be patched.
			err = errors.Join(err, client.IgnoreNotFound(r.GetClient().Status().Patch(ctx, deployer, client.MergeFrom(old))))
		}
	}(ctx)

	if deployer.IsSuspended() {
		return ctrl.Result{}, nil
	}

	result, err, needsDeletion := r.reconcileDeletionTimestamp(ctx, deployer, logger)
	if needsDeletion {
		return result, err
	}

	addedApplySetFinalizer := controllerutil.AddFinalizer(deployer, applySetPruneFinalizer)
	addedWatchFinalizer := controllerutil.AddFinalizer(deployer, resourceWatchFinalizer)
	if addedApplySetFinalizer || addedWatchFinalizer {
		if err := r.Update(ctx, deployer); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizers: %w", err)
		}

		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: pending replacement, see https://github.com/open-component-model/open-component-model/issues/2120
	}

	return r.reconcileDeployment(ctx, deployer)
}

// reconcileDeployment orchestrates the main deployment pipeline: resolve the referenced resource,
// load configuration, download the OCM resource, apply it, and track the deployed objects.
func (r *Reconciler) reconcileDeployment(ctx context.Context, deployer deliveryv1alpha1.DeployerObject) (ctrl.Result, error) {
	resource, err := r.resolveResource(ctx, deployer)
	if resource == nil || err != nil {
		return ctrl.Result{}, err
	}

	cfg, err := r.resolveConfiguration(ctx, deployer, resource)
	if err != nil {
		return ctrl.Result{}, err
	}

	pm, err := r.PluginManagerFor(ctx, cfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to create plugin manager: %w", err)
	}

	repoResolver, err := r.createRepositoryResolver(ctx, deployer, resource, cfg, pm)
	if err != nil {
		return ctrl.Result{}, err
	}

	componentDescriptor, matchedResource, notSafelyDigestible, err := r.resolveComponentAndMatchResource(ctx, deployer, resource, cfg, pm)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The Resource controller already requires a recorded digest, but the Deployer does not reuse
	// its result: it resolved the descriptor again above and downloads from that copy. The download
	// verifies content only against a recorded digest and skips verification without one. Repeat
	// the check so that a descriptor that changed since the Resource became Ready cannot lead to
	// unverified content being applied.
	if resource.Spec.VerificationPolicy != deliveryv1alpha1.VerificationPolicyNever {
		if err := ocm.RequireResourceDigest(matchedResource); err != nil {
			status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetOCMResourceFailedReason, err.Error())

			return ctrl.Result{}, fmt.Errorf("failed to verify resource: %w", err)
		}
	}

	key := buildResourceCacheKey(matchedResource, componentDescriptor, cfg, resource.Spec.Resource.ByReference.Resource.String())

	objs, err := r.DownloadCache.Load(key, func() ([]*unstructured.Unstructured, error) {
		return r.DownloadResourceWithOCM(ctx, repoResolver, componentDescriptor, matchedResource, cfg, pm)
	})
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetOCMResourceFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to download resource from OCM or retrieve it from the cache: %w", err)
	}

	watched, err := r.watchedObjects(ctx, deployer, objs)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ApplyFailed, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to determine watched resources: %w", err)
	}

	// Authorized before the apply, so that a deployer whose objects cannot be watched for drift deploys nothing.
	if err = r.authorizeWatches(ctx, deployer, watched); err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ApplyFailed, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to authorize resource watches: %w", err)
	}

	if err = r.applyWithApplySet(ctx, resource, deployer, objs); err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ApplyFailed, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to apply resources: %w", err)
	}

	// Track the applied objects for the dynamic informer manager
	if err = r.trackConcurrently(ctx, deployer, watched); err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ResourceNotSynced, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to sync deployed resources: %w", err)
	}

	updateDeployedObjectStatusReferences(objs, deployer)

	status.MarkReady(r.EventRecorder, deployer, "Applied %s:%s, resource %s",
		componentDescriptor.Component.Name, componentDescriptor.Component.Version, matchedResource.Name)

	// After MarkReady, because the events take their reason from the Ready condition.
	if notSafelyDigestible != nil {
		event.New(r.EventRecorder, deployer, nil, deliveryv1alpha1.EventSeverityError, "%s", notSafelyDigestible.Error())
	}
	if resource.Spec.VerificationPolicy == deliveryv1alpha1.VerificationPolicyNever &&
		len(resource.Spec.Resource.ByReference.ReferencePath) > 0 {
		// Only the references are unverified for certain: the download still checks a recorded resource digest.
		event.New(r.EventRecorder, deployer, nil, deliveryv1alpha1.EventSeverityError,
			"verificationPolicy of Resource %s is Never: the component references on the reference path to %s:%s are not verified",
			resource.GetName(), componentDescriptor.Component.Name, componentDescriptor.Component.Version)
	}

	return ctrl.Result{}, nil
}

// resolveResource fetches the Resource referenced by the Deployer and validates that it is ready.
// Returns (nil, nil) when the resource is not yet ready or is being deleted (non-retriable).
func (r *Reconciler) resolveResource(
	ctx context.Context,
	deployer deliveryv1alpha1.DeployerObject,
) (*deliveryv1alpha1.Resource, error) {
	resourceNamespace := deployer.GetResourceRef().Namespace
	if resourceNamespace == "" {
		resourceNamespace = deployer.GetNamespace()
	}

	resource, err := util.GetReadyObject[deliveryv1alpha1.Resource, *deliveryv1alpha1.Resource](ctx, r.Client, client.ObjectKey{
		Namespace: resourceNamespace,
		Name:      deployer.GetResourceRef().Name,
	})
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ResourceIsNotAvailable, err.Error())

		if _, ok := errors.AsType[util.NotReadyError](err); ok {
			log.FromContext(ctx).Info("resource is not available", "error", err)

			// Return the error so the caller propagates it and controller-runtime
			// requeues with the configured exponential backoff. Returning nil, nil
			// would make the caller Forget the item; with no interval on Deployer,
			// recovery would depend solely on a Resource watch event, which can be
			// missed (coalesced Ready flip) — stranding the Deployer NotReady.
			return nil, err
		}
		if _, ok := errors.AsType[util.DeletionError](err); ok {
			log.FromContext(ctx).Info("resource is not available", "error", err)

			return nil, err
		}

		return nil, fmt.Errorf("failed to get ready resource: %w", err)
	}

	if resource.Status.Resource == nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ResourceIsNotAvailable, "resource is empty in status")

		return nil, fmt.Errorf("failed to get ready resource: resource is empty in status")
	}

	return resource, nil
}

// resolveConfiguration loads the effective OCM configuration for the deployer. A NamespacedDeployer has it authorized
// against its service account. Sets deployer.Status.EffectiveOCMConfig as a side effect.
func (r *Reconciler) resolveConfiguration(
	ctx context.Context,
	deployer deliveryv1alpha1.DeployerObject,
	resource *deliveryv1alpha1.Resource,
) (*configuration.Configuration, error) {
	var configs []deliveryv1alpha1.OCMConfiguration
	var err error
	if r.Namespaced {
		configs, err = ocm.GetAuthorizedEffectiveConfig(ctx, r.GetClient(), r.Authorizer, deployer, resource)
	} else {
		configs, err = ocm.GetEffectiveConfig(ctx, r.GetClient(), deployer, resource)
	}
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetConfigurationFailedReason, err.Error())

		return nil, fmt.Errorf("failed to get effective config: %w", err)
	}

	deployer.GetDeployerStatus().EffectiveOCMConfig = configs

	cfg, err := configuration.LoadConfigurations(ctx, r.Client, deployer.GetNamespace(), configs)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetConfigurationFailedReason, err.Error())

		return nil, fmt.Errorf("failed to load configurations: %w", err)
	}

	return cfg, nil
}

// createRepositoryResolver creates an OCM repository resolver from the resource's repository spec.
func (r *Reconciler) createRepositoryResolver(
	ctx context.Context,
	deployer deliveryv1alpha1.DeployerObject,
	resource *deliveryv1alpha1.Resource,
	cfg *configuration.Configuration,
	pm *manager.PluginManager,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	repoSpec := &ocmruntime.Raw{}
	if err := json.Unmarshal(resource.Status.Component.RepositorySpec.Raw, repoSpec); err != nil {
		status.MarkNotReady(r.GetEventRecorder(), deployer, deliveryv1alpha1.GetRepositoryFailedReason, err.Error())

		return nil, fmt.Errorf("failed to decode repository spec: %w", err)
	}

	repoResolver, err := r.Resolver.RepositoryResolver(ctx, &resolution.Options{
		RepositorySpec: repoSpec,
		Configuration:  cfg,
		PluginManager:  pm,
	})
	if err != nil {
		status.MarkNotReady(r.GetEventRecorder(), deployer, deliveryv1alpha1.GetRepositoryFailedReason, err.Error())

		return nil, fmt.Errorf("failed to create repository resolver: %w", err)
	}

	return repoResolver, nil
}

// resolveComponentAndMatchResource resolves the component descriptor and finds the matching resource within it.
// notSafelyDigestible is set if the verified component version is not safely digestible. That is not a failure: the
// caller reports it as a warning event.
func (r *Reconciler) resolveComponentAndMatchResource(
	ctx context.Context,
	deployer deliveryv1alpha1.DeployerObject,
	resource *deliveryv1alpha1.Resource,
	cfg *configuration.Configuration,
	pm *manager.PluginManager,
) (_ *descriptor.Descriptor, _ *descriptor.Resource, notSafelyDigestible, _ error) {
	componentDescriptor, err := r.getEffectiveComponentDescriptor(ctx, deployer, resource, cfg, pm)
	switch {
	case errors.Is(err, ErrComponentVersionDrift):
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.ComponentDriftResolutionInProgress, err.Error())

		return nil, nil, nil, err
	case errors.Is(err, resolution.ErrNotSafelyDigestible):
		notSafelyDigestible = err
	default:
		if err != nil {
			status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetComponentVersionFailedReason, err.Error())

			return nil, nil, nil, fmt.Errorf("failed to get effective component version: %w", err)
		}
	}

	resourceIdentity := resource.Spec.Resource.ByReference.Resource
	var matchedResource *descriptor.Resource
	for i, res := range componentDescriptor.Component.Resources {
		resIdentity := res.ToIdentity()
		if resourceIdentity.Match(resIdentity, ocm.IdentityFuncIgnoreVersion()) {
			matchedResource = &componentDescriptor.Component.Resources[i]
			break
		}
	}

	if matchedResource == nil {
		err = fmt.Errorf("resource with identity %v not found in component %s:%s",
			resourceIdentity, componentDescriptor.Component.Name, componentDescriptor.Component.Version)
		status.MarkNotReady(r.EventRecorder, deployer, deliveryv1alpha1.GetOCMResourceFailedReason, err.Error())

		return nil, nil, nil, err
	}

	return componentDescriptor, matchedResource, notSafelyDigestible, nil
}

// reconcileDeletionTimestamp handles cleanup when a Deployer is being deleted.
// If the deletion timestamp is set, it removes finalizers in order: first pruning the
// ApplySet (deleting previously applied resources), then untracking watched resources.
// Each finalizer is processed one at a time with requeues between them to ensure
// sequential cleanup. The returned bool indicates whether deletion was in progress.
func (r *Reconciler) reconcileDeletionTimestamp(ctx context.Context, deployer deliveryv1alpha1.DeployerObject, logger logr.Logger) (ctrl.Result, error, bool) {
	if !deployer.GetDeletionTimestamp().IsZero() {
		var errs []error

		hasPruneSetFinalizer := controllerutil.ContainsFinalizer(deployer, applySetPruneFinalizer)

		if hasPruneSetFinalizer {
			logger.Info("pruning ApplySet before removing finalizer")
			done, err := r.pruneWithApplySet(ctx, deployer)
			switch {
			case err != nil:
				logger.Error(err, "waiting for ApplySet to be pruned before removing finalizer")
				errs = append(errs, err)
			case !done:
				return ctrl.Result{RequeueAfter: time.Second}, nil, true
			default:
				logger.Info("successfully pruned ApplySet for deployer")
				if err := r.removeFinalizer(ctx, deployer, applySetPruneFinalizer); err != nil {
					errs = append(errs, err)
				}
			}
		} else if controllerutil.ContainsFinalizer(deployer, resourceWatchFinalizer) {
			logger.Info("untracking resources before removing finalizer")
			done, err := r.Untrack(ctx, deployer)
			switch {
			case err != nil:
				logger.Error(err, "waiting for tracked resources to be unregistered before pruning")
				errs = append(errs, err)
			case !done:
				return ctrl.Result{RequeueAfter: time.Second}, nil, true
			default:
				logger.Info("successfully untracked resources")
				if err := r.removeFinalizer(ctx, deployer, resourceWatchFinalizer); err != nil {
					errs = append(errs, err)
				}
			}
		}

		if len(errs) > 0 {
			return ctrl.Result{}, fmt.Errorf("failed to cleanup deployer before deletion: %w", errors.Join(errs...)), true
		}

		// Requeue if there are still finalizers to process. Metadata-only changes
		// (like finalizer removal) do not trigger the GenerationChangedPredicate,
		// so an explicit requeue is needed.
		if controllerutil.ContainsFinalizer(deployer, applySetPruneFinalizer) ||
			controllerutil.ContainsFinalizer(deployer, resourceWatchFinalizer) {
			return ctrl.Result{Requeue: true}, nil, true //nolint:staticcheck // SA1019: pending replacement, see https://github.com/open-component-model/open-component-model/issues/2120
		}

		logger.Info("successfully cleaned up deployer before deletion")
		return ctrl.Result{}, nil, true
	}
	return ctrl.Result{}, nil, false
}

// removeFinalizer persists the removal of a finalizer. Update decodes the stored object into deployer, so the status
// set during this reconciliation is restored for the deferred status patch.
func (r *Reconciler) removeFinalizer(ctx context.Context, deployer deliveryv1alpha1.DeployerObject, finalizer string) error {
	st := deployer.GetDeployerStatus().DeepCopy()
	controllerutil.RemoveFinalizer(deployer, finalizer)
	if err := r.Update(ctx, deployer); err != nil {
		return fmt.Errorf("failed to remove finalizer %s: %w", finalizer, err)
	}
	*deployer.GetDeployerStatus() = *st

	return nil
}

func (r *Reconciler) DownloadResourceWithOCM(
	ctx context.Context,
	repoResolver resolvers.ComponentVersionRepositoryResolver,
	componentDescriptor *descriptor.Descriptor,
	resource *descriptor.Resource,
	cfg *configuration.Configuration,
	pm *manager.PluginManager,
) (objs []*unstructured.Unstructured, err error) {
	resourceBlob, err := r.downloadResourceBlob(ctx, repoResolver, componentDescriptor, resource, cfg, pm)
	if err != nil {
		return nil, fmt.Errorf("failed to download resource: %w", err)
	}

	limitedReader, err := resourceBlob.ReadCloser()
	if err != nil {
		return nil, fmt.Errorf("getting reader for resource blob: %w", err)
	}
	defer func() {
		err = errors.Join(err, limitedReader.Close())
	}()

	// Enforce resource size limit: opportunistic pre-check using declared size,
	// then wrap the reader to cap reads at the limit.
	// This only happens when a maximum resource limit is set (> 0). Otherwise, we will read the whole resource
	// regardless of its size.
	if r.MaxResourceSizeBytes > 0 {
		if sizeAware, ok := resourceBlob.(blob.SizeAware); ok {
			if size := sizeAware.Size(); size != blob.SizeUnknown && size > r.MaxResourceSizeBytes {
				err := fmt.Errorf("resource size %s exceeds maximum allowed size of %s",
					apiresource.NewQuantity(size, apiresource.BinarySI),
					apiresource.NewQuantity(r.MaxResourceSizeBytes, apiresource.BinarySI),
				)

				return nil, err
			}
		}

		limitedReader = &limitedReadCloser{Closer: limitedReader, limited: &io.LimitedReader{R: limitedReader, N: r.MaxResourceSizeBytes}}
	}

	return decodeObjectsFromManifest(limitedReader)
}

func decodeObjectsFromManifest(manifest io.ReadCloser) (_ []*unstructured.Unstructured, err error) {
	const bufferSize = 4096
	decoder := yaml.NewYAMLOrJSONDecoder(manifest, bufferSize)
	var objs []*unstructured.Unstructured
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal manifest: %w", err)
		}
		objs = append(objs, &obj)
	}

	if len(objs) == 0 {
		return nil, fmt.Errorf("no objects found in manifest")
	}

	return objs, nil
}

// localAccessScheme classifies the access types the component repository resolves locally
// (by value): local blobs and the v1 compatibility relativeOciReference. It deliberately
// does NOT register OCIImage or other remote accesses, which must go through the plugin
// manager instead.
var localAccessScheme = ocmruntime.NewScheme()

func init() {
	v2.MustAddToScheme(localAccessScheme)
	ociaccess.MustAddRelativeOCIReferenceToScheme(localAccessScheme)
}

// downloadResourceBlob downloads a resource blob using either the repository (for local blobs)
// or the plugin manager (for external access types like OCI images).
func (r *Reconciler) downloadResourceBlob(
	ctx context.Context,
	repoResolver resolvers.ComponentVersionRepositoryResolver,
	componentDescriptor *descriptor.Descriptor,
	resource *descriptor.Resource,
	cfg *configuration.Configuration,
	pm *manager.PluginManager,
) (blob.ReadOnlyBlob, error) {
	typed, err := localAccessScheme.NewObject(resource.Access.GetType())
	if err != nil {
		return nil, fmt.Errorf("failed to resolve access type: %w", err)
	}

	switch typed.(type) {
	// Both are local, repository-local accesses resolved by the component repository.
	// relativeOciReference is a v1 compatibility access migrated into v2 descriptors.
	case *v2.LocalBlob, *ociv1.RelativeOCIReference:
		repo, err := repoResolver.GetComponentVersionRepositoryForComponent(ctx,
			componentDescriptor.Component.Name,
			componentDescriptor.Component.Version)
		if err != nil {
			return nil, fmt.Errorf("failed to get repository for component %s:%s: %w",
				componentDescriptor.Component.Name, componentDescriptor.Component.Version, err)
		}
		// The component version is read again by version, so the local resource must record
		// the digest of the resolved one; otherwise a moved tag could substitute content.
		blob, err := repository.GetLocalResource(ctx, repo,
			componentDescriptor.Component.Name,
			componentDescriptor.Component.Version,
			resource)
		if err != nil {
			return nil, fmt.Errorf("failed to get local resource: %w", err)
		}

		return blob, nil
	}

	// non-local access types use the plugin manager
	resourcePlugin, err := pm.ResourcePluginRegistry.GetResourcePlugin(ctx, resource.Access)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource plugin: %w", err)
	}

	creds, err := resolveResourceCredentials(ctx, pm, resource, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve credentials: %w", err)
	}

	return resourcePlugin.DownloadResource(ctx, resource, creds)
}

// resolveResourceCredentials resolves credentials for accessing a resource.
func resolveResourceCredentials(
	ctx context.Context,
	pm *manager.PluginManager,
	resource *descriptor.Resource,
	cfg *configuration.Configuration,
) (ocmruntime.Typed, error) {
	if cfg == nil {
		return nil, nil
	}

	resourcePlugin, err := pm.ResourcePluginRegistry.GetResourcePlugin(ctx, resource.Access)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource plugin: %w", err)
	}

	id, err := resourcePlugin.GetResourceCredentialConsumerIdentity(ctx, resource)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource credential consumer identity: %w", err)
	}

	logger := log.FromContext(ctx)
	credGraph, err := setup.NewCredentialGraph(ctx, cfg.Config, setup.CredentialGraphOptions{
		PluginManager: pm,
		Logger:        &logger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create credential graph: %w", err)
	}

	creds, err := credGraph.Resolve(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve credentials: %w", err)
	}

	return creds, nil
}

// buildResourceCacheKey computes the cache key used to store/retrieve downloaded resource objects.
// It uses the digest as cache key if possible because a changed digest indicates that the resource changed. If no
// digest is available, a component version and resource identity plus the config hash, which could contain resolver
// configuration, should be sufficient.
//
// A digest is only a key if downloads verify content against it. A digest excluded from signature (NO-DIGEST or
// EXCLUDE-FROM-SIGNATURE) is not verified and may carry any value, so keying on it would let one resource's content be
// served for another's. integrity.ParseDigest applies the same rule as download verification.
func buildResourceCacheKey(
	matchedResource *descriptor.Resource,
	componentDescriptor *descriptor.Descriptor,
	cfg *configuration.Configuration,
	resourceIdentity string,
) string {
	if d, err := integrity.ParseDigest(matchedResource.Digest); err == nil && d != "" {
		return d.String()
	}

	var key string
	if cfg != nil {
		key = fmt.Sprintf("%x/", cfg.Hash)
	}

	key += componentDescriptor.Component.Name + ":" + componentDescriptor.Component.Version + "/" + resourceIdentity

	return key
}

func (r *Reconciler) createApplySet(c client.Client, reader client.Reader, deployer deliveryv1alpha1.DeployerObject, logger logr.Logger) *applyset.ApplySet {
	cfg := applyset.Config{
		Client:          c,
		Reader:          reader,
		Members:         r.memberLookup,
		RESTMapper:      r.resourceRESTMapper,
		Log:             logger,
		ParentNamespace: deployer.GetNamespace(),
	}

	return applyset.New(cfg, deployer)
}

// applyWithApplySet applies the resource objects using ApplySet for proper tracking and pruning.
// This method uses the ApplySet specification (KEP-3659) to manage sets of resources with automatic
// pruning of orphaned resources.
//
// The deployer object itself is used as the ApplySet parent, which means:
// - All deployed resources are labeled with applyset.k8s.io/part-of=<applyset-id>
// - The deployer carries annotations tracking the GroupKinds and namespaces of managed resources
// - Pruning automatically removes resources that were previously deployed but are no longer in the manifest
func (r *Reconciler) applyWithApplySet(ctx context.Context, resource *deliveryv1alpha1.Resource, deployer deliveryv1alpha1.DeployerObject, objs []*unstructured.Unstructured) error {
	logger := log.FromContext(ctx).WithValues("deployer", deployer.GetName(), "namespace", deployer.GetNamespace())

	applyClient, applyReader, err := r.applyClient(ctx, deployer)
	if err != nil {
		return err
	}

	// Use the deployer as the ApplySet parent
	// This allows us to track all resources deployed by this deployer
	set := r.createApplySet(applyClient, applyReader, deployer, logger)

	logger.Info("adding objects to ApplySet", "count", len(objs))

	resourcesToAdd := make([]applyset.Resource, 0, len(objs))
	// Add all objects to the ApplySet
	for _, obj := range objs {
		// Clone the object to avoid modifying the original
		obj := obj.DeepCopy()

		// Set ownership labels and annotations (preserving existing behavior)
		setOwnershipLabels(obj, resource, deployer, r.managedBy())
		logger.Info("set ownership labels", "labels", obj.GetLabels())
		setOwnershipAnnotations(obj, resource)
		logger.Info("set ownership annotations", "annotations", obj.GetAnnotations())

		// Default namespace and apiVersion if needed
		namespaced, err := r.defaultObj(ctx, obj, r.defaultNamespace(deployer))
		if err != nil {
			return fmt.Errorf("failed to default object %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
		}

		if r.Namespaced {
			setNamespacedDeployerAnnotation(obj, deployer)
		}

		// Set controller reference
		if r.canOwn(deployer, obj, namespaced) {
			if err := controllerutil.SetControllerReference(deployer, obj, r.Scheme, r.ownerReferenceOptions()...); err != nil {
				return fmt.Errorf("failed to set controller reference on object %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
			}
		}

		resourcesToAdd = append(resourcesToAdd, applyset.Resource{
			ID:        obj.GetName(),
			Object:    obj,
			SkipApply: false,
		})
	}

	logger.Info("projecting ApplySet and set deployer metadata")
	metadata, err := set.Project(resourcesToAdd)
	if err != nil {
		return fmt.Errorf("failed to project ApplySet: %w", err)
	}

	if err := r.setApplySetMetadata(ctx, deployer, metadata); err != nil {
		return fmt.Errorf("failed to set ApplySet metadata on deployer: %w", err)
	}

	logger.Info("applying ApplySet")
	applyResult, err := set.Apply(ctx, resourcesToAdd, applyset.ApplyMode{Concurrency: runtime.NumCPU()})
	if err != nil {
		return fmt.Errorf("failed to apply ApplySet: %w", err)
	}

	if applyResult.Errors() != nil {
		return fmt.Errorf("errors occurred during ApplySet apply: %w", applyResult.Errors())
	}

	// Log results
	logger.Info("ApplySet operation complete", "applied", len(applyResult.Applied))

	pruneResult, err := set.Prune(ctx, applyset.PruneOptions{
		KeepUIDs:          applyResult.ObservedUIDs(),
		Scope:             metadata.PruneScope(),
		Concurrency:       runtime.NumCPU(),
		PropagationPolicy: propagationPolicy(deployer),
	})
	if err != nil {
		return fmt.Errorf("failed to prune ApplySet: %w", err)
	}

	// Log prune results
	logger.Info("ApplySet prune operation complete", "pruned", len(pruneResult.Pruned))

	return nil
}

// defaultObj ensures an unstructured object has consistent API metadata before being applied.
// It performs defaulting for namespace and apiVersion based on the cluster REST mapping.
//
// Behavior:
//  1. Determines the GroupVersionKind (GVK) using the RESTMapper that is dynamically filled.
//  2. If the object is namespaced but lacks a namespace, it defaults to defaultNamespace and logs the action.
//  3. If the object's apiVersion is missing but the RESTMapper provides one, it applies that version.
//
// It reports whether the object is namespaced.
func (r *Reconciler) defaultObj(ctx context.Context, obj *unstructured.Unstructured, defaultNamespace string) (bool, error) {
	logger := log.FromContext(ctx).WithValues(
		"operation", "apply",
		"gvk", obj.GetObjectKind().GroupVersionKind().String())

	// now we default the namespace in case we do not have it from the base object.
	gvk := schema.FromAPIVersionAndKind(obj.GetAPIVersion(), obj.GetKind())
	mapping, err := r.resourceRESTMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, fmt.Errorf("failed to determine resource mapping: %w", err)
	}
	namespaced := mapping.Scope.Name() == meta.RESTScopeNameNamespace
	if namespaced && obj.GetNamespace() == "" {
		logger.Info("namespace will be defaulted", "defaultNamespace", defaultNamespace)
		obj.SetNamespace(defaultNamespace)
	}
	if gvk.Version == "" && mapping.GroupVersionKind.Version != "" {
		logger.Info("apiVersion will be defaulted to match discovered rest mapping", "defaultAPIVersion", mapping.GroupVersionKind.Version)
		gvk.Version = mapping.GroupVersionKind.Version
		obj.SetGroupVersionKind(gvk)
	}
	return namespaced, nil
}

// trackConcurrently tracks the objects for the deployer concurrently.
//
// See track for more details on how the objects are tracked.
func (r *Reconciler) trackConcurrently(ctx context.Context, deployer deliveryv1alpha1.DeployerObject, objs []*unstructured.Unstructured) error {
	eg, egctx := errgroup.WithContext(ctx)

	for i := range objs {
		eg.Go(func() error {
			return r.track(egctx, deployer, objs[i])
		})
	}

	return eg.Wait()
}

// track registers the object for the deployer and tracks it.
// It checks if the resource watch is already registered and synced. If not, it registers the watch and returns an error
// indicating that the object is not yet registered and synced.
// If the resource watch is already registered and synced, it skips the registration and returns nil.
func (r *Reconciler) track(ctx context.Context, deployer deliveryv1alpha1.DeployerObject, obj client.Object) error {
	logger := log.FromContext(ctx)

	if r.joinResourceWatch(deployer, obj) {
		logger.Info("object is already registered and synced, skipping registration")
	} else {
		logger.Info("registering watch from deployer", "obj", obj.GetName())
		select {
		case r.resourceWatchChannel <- watchEvent(deployer, obj):
		case <-ctx.Done():
			return fmt.Errorf("context canceled while unregistering resource watch for deployer %s: %w", deployer.GetName(), ctx.Err())
		}

		return fmt.Errorf("object is not yet registered and synced, waiting for registration")
	}

	return nil
}

// watchEvent snapshots the deployer: the informer manager consumes events on its own
// goroutines while this reconcile keeps mutating the live object (e.g. decoding the status patch response).
func watchEvent(deployer deliveryv1alpha1.DeployerObject, obj client.Object) dynamic.Event {
	return dynamic.Event{
		Parent: deployer.DeepCopyObject().(client.Object), //nolint:forcetypeassert // deep copies keep the concrete deployer type
		Child:  obj,
	}
}

// getEffectiveComponentDescriptor retrieves the effective component descriptor for the resource.
// The resource status tells us which component version was resolved for the resource. However, making sure the
// integrity of that component version is still intact is tricky.
//
//   - If the resource is from the same component version as the component from the component CR, we need to check for
//     verifications on the component CR and add them to the repository to make sure they are used for
//     verification (if any).
//   - If the resource is from a component version that was resolved through a reference path in the resource
//     controller, we need to resolve the path again starting from the component specified in the component CR, to make
//     sure we get the same component version with an intact integrity chain. The verification policy of the resource
//     applies to the references on that path; with Never, they are not checked.
func (r *Reconciler) getEffectiveComponentDescriptor(
	ctx context.Context,
	deployer deliveryv1alpha1.DeployerObject,
	resource *deliveryv1alpha1.Resource,
	cfg *configuration.Configuration,
	pm *manager.PluginManager,
) (*descriptor.Descriptor, error) {
	// We get the (ready) component CR to compare the component version used in the component and resource
	// controller.
	component, err := util.GetReadyObject[deliveryv1alpha1.Component, *deliveryv1alpha1.Component](ctx, r.Client, client.ObjectKey{
		Namespace: resource.GetNamespace(),
		Name:      resource.Spec.ComponentRef.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get ready component: %w", err)
	}

	repoSpecComponent := &ocmruntime.Raw{}
	if err := ocmruntime.NewScheme(ocmruntime.WithAllowUnknown()).Decode(
		bytes.NewReader(component.Status.Component.RepositorySpec.Raw), repoSpecComponent); err != nil {
		return nil, fmt.Errorf("failed to decode repository spec: %w", err)
	}

	// The verifications apply to the parent component version only; component versions resolved through a
	// reference path are integrity-checked against their reference digest instead, unless the policy is Never.
	verifications, err := verification.GetVerifications(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get verifications: %w", err)
	}

	resolveOpts := &resolution.Options{
		RepositorySpec: repoSpecComponent,
		Configuration:  cfg,
		PluginManager:  pm,
	}

	componentDescriptorComponent, err := r.Resolver.GetComponentVersion(ctx, resolveOpts,
		resolution.Verification{Verifications: verifications},
		component.Status.Component.Component,
		component.Status.Component.Version)
	// Only return the error if it is not of type `ErrNotSafelyDigestible`. If it is of that type, we need to check
	// if there is a reference path to resolve.
	if err != nil && !errors.Is(err, resolution.ErrNotSafelyDigestible) {
		return nil, fmt.Errorf("failed to get component version: %w", err)
	}

	// Early return if the component version from the component and resource status are the same.
	// Returning the error as well as this could be of type `ErrNotSafelyDigestible`, which is a fallthrough with
	// an error event. The error will be checked in the calling code.
	if component.Status.Component.Component == resource.Status.Component.Component &&
		component.Status.Component.Version == resource.Status.Component.Version {
		return componentDescriptorComponent, err
	}

	// If the component CR got an update while the deployer reconciler is already running, it is possible that the
	// component version in the component and resource CR are different, but the component version from the resource
	// status is not resolved through a reference path.
	// In this case we do nothing and wait for the resource.
	if len(resource.Spec.Resource.ByReference.ReferencePath) == 0 {
		log.FromContext(ctx).Info("component version from resource status differs from component version from component, but no reference path provided",
			"resourceComponent", resource.Status.Component.Component,
			"resourceVersion", resource.Status.Component.Version,
			"componentComponent", component.Status.Component.Component,
			"componentVersion", component.Status.Component.Version)

		return nil, ErrComponentVersionDrift
	}

	resourceDescriptor, _, errReferencePath := ocm.ResolveReferencePath(
		ctx,
		r.Resolver,
		componentDescriptorComponent,
		resource.Spec.Resource.ByReference.ReferencePath,
		resolveOpts,
		resource.Spec.VerificationPolicy,
	)
	if errReferencePath != nil {
		return nil, fmt.Errorf("failed to resolve resource reference path: %w", errReferencePath)
	}

	// err may carry ErrNotSafelyDigestible of the parent, which the caller reports as an event.
	return resourceDescriptor, err
}

func updateDeployedObjectStatusReferences[T client.Object](objs []T, deployer deliveryv1alpha1.DeployerObject) {
	for _, obj := range objs {
		apiVersion, kind := obj.GetObjectKind().GroupVersionKind().ToAPIVersionAndKind()
		ref := deliveryv1alpha1.DeployedObjectReference{
			APIVersion: apiVersion,
			Kind:       kind,
			Name:       obj.GetName(),
			Namespace:  obj.GetNamespace(),
			UID:        obj.GetUID(),
		}
		st := deployer.GetDeployerStatus()
		if idx := slices.IndexFunc(st.Deployed, func(reference deliveryv1alpha1.DeployedObjectReference) bool {
			return reference.UID == obj.GetUID()
		}); idx < 0 {
			st.Deployed = append(st.Deployed, ref)
		} else {
			st.Deployed[idx] = ref
		}
	}
}
