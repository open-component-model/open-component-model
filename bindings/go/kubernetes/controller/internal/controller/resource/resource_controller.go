package resource

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/fields"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/event"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/util"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/pkg/configuration"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type Reconciler struct {
	*ocm.BaseReconciler

	// Resolver provides repository resolution and verification for resource reconciliation.
	Resolver *resolution.Resolver

	// Authorizer reviews the OCM configuration the reconciled object reads against its service account.
	Authorizer *serviceaccount.Authorizer
}

var _ ocm.Reconciler = (*Reconciler)(nil)

var deployerIndex = "Resource.spec.resourceRef"

func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, concurrency int) error {
	if r.Authorizer == nil {
		return errors.New("an authorizer is required")
	}

	// Build index for resources that reference a component to make sure that we get notified when a component changes.
	const fieldName = "spec.componentRef.name"
	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.Resource{}, fieldName, func(obj client.Object) []string {
		resource, ok := obj.(*v1alpha1.Resource)
		if !ok {
			return nil
		}

		return []string{resource.Spec.ComponentRef.Name}
	}); err != nil {
		return err
	}

	// This index is required to get all deployers that reference a resource. This is required to make sure that when
	// deleting the resource, no deployer exists anymore that references that resource.
	for _, deployerType := range []client.Object{&v1alpha1.Deployer{}, &v1alpha1.NamespacedDeployer{}} {
		if err := mgr.GetFieldIndexer().IndexField(
			ctx,
			deployerType,
			deployerIndex,
			func(obj client.Object) []string {
				deployer, ok := obj.(v1alpha1.DeployerObject)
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
			return fmt.Errorf("failed setting index fields: %w", err)
		}
	}

	// Ensure to reconcile the resource when a deployer changes that references this resource. We want to
	// reconcile because the resource-finalizer makes sure that the resource is only deleted when
	// it is not referenced by any deployer anymore. So, when the resource is already marked for deletion, we
	// want to get notified about deployer changes (e.g. deletion) to remove the resource-finalizer
	// respectively.
	enqueueDeletingResource := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		deployer, ok := obj.(v1alpha1.DeployerObject)
		if !ok {
			return []reconcile.Request{}
		}

		resource := &v1alpha1.Resource{}
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: deployer.GetResourceRef().Namespace,
			Name:      deployer.GetResourceRef().Name,
		}, resource); err != nil {
			return []reconcile.Request{}
		}

		// Only reconcile if the resource is marked for deletion
		if resource.GetDeletionTimestamp().IsZero() {
			return []reconcile.Request{}
		}

		return []reconcile.Request{
			{NamespacedName: k8stypes.NamespacedName{
				Namespace: resource.GetNamespace(),
				Name:      resource.GetName(),
			}},
		}
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Resource{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Watch for component-events that are referenced by resources
		Watches(
			&v1alpha1.Component{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				component, ok := obj.(*v1alpha1.Component)
				if !ok {
					return []reconcile.Request{}
				}

				// Get list of resources that reference the component
				list := &v1alpha1.ResourceList{}
				if err := r.List(ctx, list,
					client.InNamespace(component.GetNamespace()),
					client.MatchingFields{fieldName: component.GetName()}); err != nil {
					return []reconcile.Request{}
				}

				// For every resource that references the component create a reconciliation request for that resource
				requests := make([]reconcile.Request, 0, len(list.Items))
				for _, resource := range list.Items {
					requests = append(requests, reconcile.Request{
						NamespacedName: k8stypes.NamespacedName{
							Namespace: resource.GetNamespace(),
							Name:      resource.GetName(),
						},
					})
				}

				return requests
			}), builder.WithPredicates(ocm.ComponentInfoChangedPredicate{})).
		Watches(&v1alpha1.Deployer{}, enqueueDeletingResource).
		Watches(&v1alpha1.NamespacedDeployer{}, enqueueDeletingResource).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			RateLimiter:             r.RateLimit.Limiter(),
		}).
		Complete(r)
}

// +kubebuilder:rbac:groups=delivery.ocm.software,resources=resources,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=resources/status,verbs=get;update;patch

//nolint:cyclop,funlen,gocognit,maintidx // we do not want to cut the function at arbitrary points
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("starting reconciliation")

	resource := &v1alpha1.Resource{}
	if err := r.Get(ctx, req.NamespacedName, resource); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	old := resource.DeepCopy()
	defer func(ctx context.Context) {
		status.UpdateBeforePatch(resource, r.EventRecorder, 0, err)
		if !equality.Semantic.DeepEqual(resource.Status, old.Status) {
			err = errors.Join(err, r.GetClient().Status().Patch(ctx, resource, client.MergeFrom(old)))
		}
	}(ctx)

	logger.Info("preparing reconciling resource")
	if resource.Spec.Suspend {
		return ctrl.Result{}, nil
	}

	if !resource.GetDeletionTimestamp().IsZero() {
		logger.Info("resource is marked for deletion, attempting cleanup")
		// The resource should only be deleted if no deployer of either kind exists that references that resource.
		names, err := r.referencingDeployers(ctx, resource)
		if err != nil {
			status.MarkNotReady(r.EventRecorder, resource, v1alpha1.DeletionFailedReason, err.Error())

			return ctrl.Result{}, err
		}

		if len(names) > 0 {
			msg := fmt.Sprintf(
				"resource cannot be removed as deployers are still referencing it: %s",
				strings.Join(names, ","),
			)
			status.MarkNotReady(r.EventRecorder, resource, v1alpha1.DeletionFailedReason, msg)

			return ctrl.Result{}, errors.New(msg)
		}

		if updated := controllerutil.RemoveFinalizer(resource, v1alpha1.ResourceFinalizer); updated {
			if err := r.Update(ctx, resource); err != nil {
				status.MarkNotReady(r.EventRecorder, resource, v1alpha1.DeletionFailedReason, err.Error())

				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
			}

			return ctrl.Result{}, nil
		}

		status.MarkNotReady(
			r.EventRecorder,
			resource,
			v1alpha1.DeletionFailedReason,
			"resource is being deleted and still has existing finalizers",
		)

		return ctrl.Result{}, nil
	}

	if updated := controllerutil.AddFinalizer(resource, v1alpha1.ResourceFinalizer); updated {
		if err := r.Update(ctx, resource); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err)
		}

		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: pending replacement, see https://github.com/open-component-model/open-component-model/issues/2120
	}

	component, err := util.GetReadyObject[v1alpha1.Component, *v1alpha1.Component](ctx, r.Client, client.ObjectKey{
		Namespace: resource.GetNamespace(),
		Name:      resource.Spec.ComponentRef.Name,
	})
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.ResourceIsNotAvailable, err.Error())

		var notReadyErr util.NotReadyError
		var deletionErr util.DeletionError
		if errors.As(err, &notReadyErr) || errors.As(err, &deletionErr) {
			logger.Info("component is not available", "error", err)

			// Return the error so controller-runtime requeues this Resource with
			// the configured exponential backoff. Returning ctrl.Result{}, nil
			// here would Forget the item and leave recovery solely to a Component
			// watch event, which can be missed (e.g. a coalesced Ready flip during
			// the Component's periodic resync) — stranding the Resource NotReady
			// indefinitely even though its Component has since become ready. The
			// Resource type has no Interval/RequeueAfter of its own, so the
			// error-driven backoff is the only self-healing requeue available.
			return ctrl.Result{}, err
		}

		return ctrl.Result{}, fmt.Errorf("failed to get ready component: %w", err)
	}

	if component.Status.Component.RepositorySpec == nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.ResourceIsNotAvailable, "repository spec in component status must not be nil")

		return ctrl.Result{}, fmt.Errorf("repository spec in component status must not be nil for component: %s", component.Name)
	}

	logger.Info("reconciling resource")
	configs, err := ocm.GetAuthorizedEffectiveConfig(ctx, r.GetClient(), r.Authorizer, resource, component)
	if err != nil {
		status.MarkNotReady(r.GetEventRecorder(), resource, v1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to configure context: %w", err)
	}

	// The deferred status patch persists it, even if a later step fails.
	resource.Status.EffectiveOCMConfig = configs

	repoSpec := &runtime.Raw{}
	if err := runtime.NewScheme(runtime.WithAllowUnknown()).Decode(
		bytes.NewReader(component.Status.Component.RepositorySpec.Raw), repoSpec); err != nil {
		status.MarkNotReady(r.GetEventRecorder(), resource, v1alpha1.GetRepositoryFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to decode repository spec: %w", err)
	}

	cfg, err := configuration.LoadConfigurations(ctx, r.Client, resource.GetNamespace(), configs)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to load configurations: %w", err)
	}

	pm, err := r.PluginManagerFor(ctx, cfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to create plugin manager: %w", err)
	}

	// The verifications apply to the component version the resource belongs to, not to the component versions
	// resolved through a reference path below, which are integrity-checked against their reference digest unless
	// the verification policy is Never.
	verifications, err := verification.GetVerifications(cfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to get verifications: %w", err)
	}

	resolveOpts := &resolution.Options{
		RepositorySpec: repoSpec,
		Configuration:  cfg,
		PluginManager:  pm,
	}

	referencedDescriptor, err := r.Resolver.GetComponentVersion(ctx, resolveOpts,
		resolution.Verification{Verifications: verifications},
		component.Status.Component.Component,
		component.Status.Component.Version)
	var notSafelyDigestible error
	switch {
	case errors.Is(err, resolution.ErrNotSafelyDigestible):
		// Not a failure: reported as a warning event once the resource is Ready.
		notSafelyDigestible = err
	default:
		if err != nil {
			status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetComponentVersionFailedReason, err.Error())

			return ctrl.Result{}, fmt.Errorf("failed to get component version: %w", err)
		}
	}

	startRetrievingResource := time.Now()
	logger.V(1).Info("resolving reference path", "referencePath", resource.Spec.Resource.ByReference.ReferencePath)
	resourceDescriptor, resourceRepoSpec, err := ocm.ResolveReferencePath(
		ctx,
		r.Resolver,
		referencedDescriptor,
		resource.Spec.Resource.ByReference.ReferencePath,
		resolveOpts,
		resource.Spec.VerificationPolicy,
	)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetOCMResourceFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to resolve reference path: %w", err)
	}

	resourceIdentity := resource.Spec.Resource.ByReference.Resource
	var matchedResource *descriptor.Resource
	for i, res := range resourceDescriptor.Component.Resources {
		resIdentity := res.ToIdentity()
		if resourceIdentity.Match(resIdentity, ocm.IdentityFuncIgnoreVersion()) {
			matchedResource = &resourceDescriptor.Component.Resources[i]
			break
		}
	}

	if matchedResource == nil {
		err := fmt.Errorf("resource with identity %v not found in component %s:%s",
			resourceIdentity, resourceDescriptor.Component.Name, resourceDescriptor.Component.Version)
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetOCMResourceFailedReason, err.Error())

		return ctrl.Result{}, err
	}

	if resource.Spec.VerificationPolicy != v1alpha1.VerificationPolicyNever {
		logger.V(1).Info("verifying resource")

		if err = ocm.RequireResourceDigest(matchedResource); err != nil {
			status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetOCMResourceFailedReason, err.Error())

			return ctrl.Result{}, fmt.Errorf("failed to verify resource: %w", err)
		}

		if ocm.IsLocalResource(matchedResource) {
			// Local resources are checked against the digest their repository stores them
			// under; only content it cannot check that way is downloaded.
			err = ocm.VerifyLocalResource(ctx, r.Resolver, resolveOpts, resourceDescriptor, matchedResource)
		} else {
			matchedResource, err = ocm.VerifyResource(ctx, pm, matchedResource, cfg)
		}
		if err != nil {
			status.MarkNotReady(r.EventRecorder, resource, v1alpha1.GetOCMResourceFailedReason, err.Error())

			return ctrl.Result{}, fmt.Errorf("failed to verify resource: %w", err)
		}
	}

	logger.V(1).Info("retrieved resource", "component", fmt.Sprintf("%s:%s", resourceDescriptor.Component.Name, resourceDescriptor.Component.Version),
		"resource", matchedResource.Name, "duration", time.Since(startRetrievingResource))

	resourceRepoSpecData, err := json.Marshal(resourceRepoSpec, runtime.JSONOptions)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.MarshalFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to marshal final repository spec: %w", err)
	}

	if err = setResourceStatus(ctx, configs, resource, matchedResource, &v1alpha1.ComponentInfo{
		RepositorySpec: &apiextensionsv1.JSON{Raw: resourceRepoSpecData},
		Component:      resourceDescriptor.Component.Name,
		Version:        resourceDescriptor.Component.Version,
	}); err != nil {
		status.MarkNotReady(r.EventRecorder, resource, v1alpha1.StatusSetFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to set resource status: %w", err)
	}

	status.MarkReady(r.EventRecorder, resource, "Applied version %s", matchedResource.Version)

	// After MarkReady, because the events take their reason from the Ready condition.
	if notSafelyDigestible != nil {
		event.New(r.EventRecorder, resource, nil, v1alpha1.EventSeverityError, "%s", notSafelyDigestible.Error())
	}
	if resource.Spec.VerificationPolicy == v1alpha1.VerificationPolicyNever {
		unverified := fmt.Sprintf("resource %s of component version %s:%s is not verified",
			matchedResource.Name, resourceDescriptor.Component.Name, resourceDescriptor.Component.Version)
		if len(resource.Spec.Resource.ByReference.ReferencePath) > 0 {
			unverified += ", nor are the component references on the reference path to it"
		}
		event.New(r.EventRecorder, resource, nil, v1alpha1.EventSeverityError, "verificationPolicy is Never: %s", unverified)
	}

	return ctrl.Result{}, nil
}

// setResourceStatus updates the resource status with all required information.
func setResourceStatus(
	ctx context.Context,
	configs []v1alpha1.OCMConfiguration,
	resource *v1alpha1.Resource,
	res *descriptor.Resource,
	component *v1alpha1.ComponentInfo,
) error {
	log.FromContext(ctx).V(1).Info("updating resource status")

	info, err := buildResourceInfo(res)
	if err != nil {
		return fmt.Errorf("building resource info: %w", err)
	}
	resource.Status.Resource = info

	if err := ComputeAdditionalStatusFields(ctx, res, resource, component); err != nil {
		return fmt.Errorf("evaluating additional status fields: %w", err)
	}

	resource.Status.EffectiveOCMConfig = configs
	resource.Status.Component = component

	return nil
}

// buildResourceInfo constructs a ResourceInfo from a descriptor resource.
func buildResourceInfo(res *descriptor.Resource) (*v1alpha1.ResourceInfo, error) {
	raw, err := json.Marshal(res.Access, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("marshaling access spec: %w", err)
	}

	labels, err := convertLabels(res.Labels)
	if err != nil {
		return nil, fmt.Errorf("converting labels: %w", err)
	}

	return &v1alpha1.ResourceInfo{
		Name:          res.Name,
		Type:          res.Type,
		Version:       res.Version,
		ExtraIdentity: res.ExtraIdentity,
		Access:        apiextensionsv1.JSON{Raw: raw},
		Digest:        descriptor.ConvertToV2Digest(res.Digest),
		Labels:        labels,
	}, nil
}

// convertLabels maps descriptor labels to API Label objects.
func convertLabels(in []descriptor.Label) ([]v1alpha1.Label, error) {
	out := make([]v1alpha1.Label, len(in))
	for i, l := range in {
		valueBytes, err := json.Marshal(l.Value, runtime.JSONOptions)
		if err != nil {
			return nil, fmt.Errorf("marshaling label %q value: %w", l.Name, err)
		}
		out[i] = v1alpha1.Label{
			Name:    l.Name,
			Value:   apiextensionsv1.JSON{Raw: valueBytes},
			Version: l.Version,
			Signing: l.Signing,
		}
	}

	return out, nil
}

// referencingDeployers returns the names of all Deployers and NamespacedDeployers referencing the resource.
func (r *Reconciler) referencingDeployers(ctx context.Context, resource *v1alpha1.Resource) ([]string, error) {
	opts := &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(
			deployerIndex,
			client.ObjectKeyFromObject(resource).String(),
		),
	}

	deployers := &v1alpha1.DeployerList{}
	if err := r.List(ctx, deployers, opts); err != nil {
		return nil, fmt.Errorf("failed to list deployers: %w", err)
	}

	namespacedDeployers := &v1alpha1.NamespacedDeployerList{}
	if err := r.List(ctx, namespacedDeployers, opts); err != nil {
		return nil, fmt.Errorf("failed to list namespaced deployers: %w", err)
	}

	names := make([]string, 0, len(deployers.Items)+len(namespacedDeployers.Items))
	for _, deployer := range deployers.Items {
		names = append(names, deployer.Name)
	}
	for _, deployer := range namespacedDeployers.Items {
		names = append(names, client.ObjectKeyFromObject(&deployer).String())
	}

	return names, nil
}
