package component

import (
	"bytes"
	"context"
	"crypto"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/fields"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	versioningspec "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha3"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/event"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/util"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/pkg/configuration"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
	"ocm.software/open-component-model/bindings/go/signing"
)

// Reconciler reconciles a Component object.
type Reconciler struct {
	*ocm.BaseReconciler

	// Resolver provides repository resolution and verification for component reconciliation.
	Resolver *resolution.Resolver

	// Authorizer reviews the OCM configuration the reconciled object reads against its service account.
	Authorizer *serviceaccount.Authorizer
}

var _ ocm.Reconciler = (*Reconciler)(nil)

var (
	resourceIndex  = ".spec.componentRef.Name"
	discoveryIndex = "Discovery.spec.componentRef.name"
)

// versionRangeChars are whitespace and range-operator characters that cannot
// appear in a literal version tag. They keep range expressions off the
// exact-version fast path even when a custom scheme regex is unanchored.
const versionRangeChars = " \t\r\n<>=!~^*,|"

// SetupWithManager sets up the controller with the Manager. Manager bootstrap
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, concurrency int) error {
	if r.Authorizer == nil {
		return errors.New("an authorizer is required")
	}

	// Create index for repository reference name from components to make sure to reconcile, when the base ocm-
	// repository changes.
	const fieldName = "spec.repositoryRef.name"
	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.Component{}, fieldName, func(obj client.Object) []string {
		component, ok := obj.(*v1alpha1.Component)
		if !ok {
			return nil
		}

		return []string{component.Spec.RepositoryRef.Name}
	}); err != nil {
		return fmt.Errorf("failed setting index fields: %w", err)
	}

	// This index is required to get all resources that reference a component. This is required to make sure that when
	// deleting the component, no resource exists anymore that references that component.
	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.Resource{}, resourceIndex, func(obj client.Object) []string {
		resource, ok := obj.(*v1alpha1.Resource)
		if !ok {
			return nil
		}

		return []string{resource.Spec.ComponentRef.Name}
	}); err != nil {
		return fmt.Errorf("failed setting index fields: %w", err)
	}
	// This index is required to get all discoveries that reference a component. This is required to make sure that when
	// deleting the component, no discovery exists anymore that references that component.
	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.Discovery{}, discoveryIndex, func(obj client.Object) []string {
		discovery, ok := obj.(*v1alpha1.Discovery)
		if !ok {
			return nil
		}

		return []string{discovery.Spec.ComponentRef.Name}
	}); err != nil {
		return fmt.Errorf("failed setting index fields: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Component{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&v1alpha1.Repository{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				repository, ok := obj.(*v1alpha1.Repository)
				if !ok {
					return []reconcile.Request{}
				}

				// Get list of components that reference the repository
				list := &v1alpha1.ComponentList{}
				if err := r.List(ctx, list,
					client.InNamespace(repository.GetNamespace()),
					client.MatchingFields{fieldName: repository.GetName()}); err != nil {
					return []reconcile.Request{}
				}

				// For every component that references the repository create a reconciliation request for that
				// component
				requests := make([]reconcile.Request, 0, len(list.Items))
				for _, component := range list.Items {
					requests = append(requests, reconcile.Request{
						Namespace: component.GetNamespace(),
						Name:      component.GetName(),
					})
				}

				return requests
			})).
		// Ensure to reconcile the component when an OCM resource or discovery changes that references this
		// component. We want to reconcile because the component-finalizer makes sure that the component is only
		// deleted when it is not referenced by any resource or discovery anymore. So, when the component is already
		// marked for deletion, we want to get notified about reference changes (e.g. deletion or retargeting) to
		// remove the component-finalizer respectively. Update events map both the old and the new reference, so
		// retargeting releases the previously referenced Component.
		Watches(&v1alpha1.Resource{}, handler.EnqueueRequestsFromMapFunc(r.mapToDeletingComponent)).
		Watches(&v1alpha1.Discovery{}, handler.EnqueueRequestsFromMapFunc(r.mapToDeletingComponent)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			RateLimiter:             r.RateLimit.Limiter(),
		}).
		Complete(r)
}

// mapToDeletingComponent maps a Resource or Discovery event to a reconcile
// request for the Component it references, but only when that Component exists
// and is marked for deletion. It is the reverse mapping for the Component
// deletion guard: deleting or retargeting a reference must release the
// previously referenced Component. Update events are mapped for both the old
// and the new reference by controller-runtime, so retargeting releases the old
// Component as well. Unsupported object types and lookup failures yield no
// requests.
func (r *Reconciler) mapToDeletingComponent(ctx context.Context, obj client.Object) []reconcile.Request {
	var refName string
	switch o := obj.(type) {
	case *v1alpha1.Resource:
		refName = o.Spec.ComponentRef.Name
	case *v1alpha1.Discovery:
		refName = o.Spec.ComponentRef.Name
	default:
		return nil
	}

	key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: refName}
	component := &v1alpha1.Component{}
	if err := r.Get(ctx, key, component); err != nil {
		return nil
	}

	// Only reconcile if the component is marked for deletion.
	if component.GetDeletionTimestamp().IsZero() {
		return nil
	}

	return []reconcile.Request{{NamespacedName: key}}
}

// +kubebuilder:rbac:groups=delivery.ocm.software,resources=components,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=components/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=delivery.ocm.software,resources=components/finalizers,verbs=update

// +kubebuilder:rbac:groups="",resources=secrets;configmaps;serviceaccounts,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

//nolint:funlen,cyclop // we do not want to cut the function at arbitrary points
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("starting reconciliation")

	component := &v1alpha1.Component{}
	if err := r.Get(ctx, req.NamespacedName, component); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	old := component.DeepCopy()
	defer func(ctx context.Context) {
		status.UpdateBeforePatch(component, r.EventRecorder, component.GetRequeueAfter(), err)
		if !equality.Semantic.DeepEqual(component.Status, old.Status) {
			err = errors.Join(err, r.GetClient().Status().Patch(ctx, component, client.MergeFrom(old)))
		}
	}(ctx)

	if !component.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, r.reconcileDelete(ctx, component)
	}

	if updated := controllerutil.AddFinalizer(component, v1alpha1.ComponentFinalizer); updated {
		if err := r.Update(ctx, component); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err)
		}

		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: pending replacement, see https://github.com/open-component-model/open-component-model/issues/2120
	}

	if component.Spec.Suspend {
		logger.Info("component is suspended, skipping reconciliation")

		return ctrl.Result{}, nil
	}

	logger.Info("prepare reconciling component")
	repo, err := util.GetReadyObject[v1alpha1.Repository, *v1alpha1.Repository](ctx, r.Client, client.ObjectKey{
		Namespace: component.GetNamespace(),
		Name:      component.Spec.RepositoryRef.Name,
	})
	if err != nil {
		// Note: Marking the component as not ready, when the repository is not ready is not completely valid. As the
		// component was potentially ready, then the repository changed, but that does not necessarily mean that the
		// component is not ready as well.
		// However, as the component is hard-dependant on the repository, we decided to mark it not ready as well.
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetResourceFailedReason, "OCM Repository is not ready")

		var notReadyErr util.NotReadyError
		var deletionErr util.DeletionError
		if errors.As(err, &notReadyErr) || errors.As(err, &deletionErr) {
			logger.Info("repository is not available", "error", err)

			// Return the error so controller-runtime requeues with the configured
			// exponential backoff. Returning ctrl.Result{}, nil would Forget the
			// item and leave recovery solely to a Repository watch event, which can
			// be missed (e.g. a coalesced Ready flip) — stranding the Component
			// NotReady until the next periodic interval resync papers over it.
			return ctrl.Result{}, err
		}

		return ctrl.Result{}, fmt.Errorf("failed to get ready repository: %w", err)
	}

	logger.Info("reconciling component")
	configs, err := ocm.GetAuthorizedEffectiveConfig(ctx, r.GetClient(), r.Authorizer, component, repo)
	if err != nil {
		status.MarkNotReady(r.GetEventRecorder(), component, v1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, err
	}

	// The deferred status patch persists it, even if a later step fails.
	component.Status.EffectiveOCMConfig = configs

	repoSpec := &runtime.Raw{}
	if err := runtime.NewScheme(runtime.WithAllowUnknown()).Decode(bytes.NewReader(repo.Spec.RepositorySpec.Raw), repoSpec); err != nil {
		status.MarkNotReady(r.GetEventRecorder(), component, v1alpha1.GetRepositoryFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to decode repository spec: %w", err)
	}

	cfg, err := configuration.LoadConfigurations(ctx, r.Client, component.GetNamespace(), configs)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to load configurations: %w", err)
	}

	var genericCfg *genericv1.Config
	if cfg != nil {
		genericCfg = cfg.Config
	}
	registry, err := versioningspec.RegistryFromConfig(genericCfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to build versioning registry: %w", err)
	}

	pm, err := r.PluginManagerFor(ctx, cfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetConfigurationFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to create plugin manager: %w", err)
	}

	verifications, err := verification.GetVerifications(cfg)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to get verifications: %w", err)
	}

	selector, err := component.Spec.EffectiveVersion()
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.CheckVersionFailedReason, err.Error())

		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("invalid version selector: %w", err))
	}

	resolveOpts := &resolution.Options{
		RepositorySpec: repoSpec,
		Configuration:  cfg,
		PluginManager:  pm,
	}

	var resolved resolvedVersion
	if selector.Alias != "" {
		resolved, err = r.reconcileByAlias(ctx, component, resolveOpts, verifications, registry, selector.Alias)
	} else {
		resolved, err = r.reconcileByConstraint(ctx, component, resolveOpts, verifications, registry)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if resolved.notSafelyDigestibleErr != nil {
		// Ignore error, but log event
		event.New(r.EventRecorder, component, nil, v1alpha1.EventSeverityError, "%s", resolved.notSafelyDigestibleErr.Error())
	}

	// The status digest only detects changes (replication re-transfers on a new
	// value), it is never a signature. It names a concrete algorithm, not the
	// default or the jsonNormalisation/v3 alias: both can resolve differently in
	// a later release, which would change this digest for every Component and
	// reconcile everything watching it once.
	digestSpec, err := signing.GenerateDigest(ctx, resolved.desc, slog.New(logr.ToSlogHandler(logger)), v4alpha3.Algorithm, crypto.SHA256.String())
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return ctrl.Result{}, fmt.Errorf("failed to generate digest: %w", err)
	}

	logger.Info("updating status")
	component.Status.Component = v1alpha1.ComponentInfo{
		RepositorySpec: repo.Spec.RepositorySpec,
		Component:      component.Spec.Component,
		Version:        resolved.version,
		Alias:          resolved.alias,
		Digest: &v2.Digest{
			HashAlgorithm:          digestSpec.HashAlgorithm,
			NormalisationAlgorithm: digestSpec.NormalisationAlgorithm,
			Value:                  digestSpec.Value,
		},
	}

	status.MarkReady(r.EventRecorder, component, "Applied version %s", resolved.version)

	return status.RequeueResult(component, component.GetRequeueAfter()), nil
}

type resolvedVersion struct {
	desc                   *descriptor.Descriptor
	version                string
	alias                  string
	notSafelyDigestibleErr error
}

func (r *Reconciler) reconcileByAlias(
	ctx context.Context,
	component *v1alpha1.Component,
	resolveOpts *resolution.Options,
	verifications []verification.Verification,
	registry *versioning.Registry,
	alias string,
) (resolvedVersion, error) {
	if err := validateAliasAgainstRegistry(registry, alias); err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.CheckVersionFailedReason, err.Error())

		return resolvedVersion{}, err
	}

	var notSafelyDigestibleErr error
	desc, err := r.Resolver.GetComponentVersion(ctx, resolveOpts,
		resolution.Verification{Verifications: verifications},
		component.Spec.Component, alias)
	switch {
	case errors.Is(err, resolution.ErrNotSafelyDigestible):
		notSafelyDigestibleErr = err
	case err != nil:
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return resolvedVersion{}, fmt.Errorf("failed to get component version for alias %q: %w", alias, err)
	}

	if err := validateResolvedDescriptor(desc, component.Spec.Component); err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return resolvedVersion{}, err
	}

	version, err := checkResolvedAliasVersion(registry, component, alias, desc.Component.Version)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.CheckVersionFailedReason, err.Error())

		return resolvedVersion{}, err
	}

	return resolvedVersion{
		desc:                   desc,
		version:                version,
		alias:                  alias,
		notSafelyDigestibleErr: notSafelyDigestibleErr,
	}, nil
}

func (r *Reconciler) reconcileByConstraint(
	ctx context.Context,
	component *v1alpha1.Component,
	resolveOpts *resolution.Options,
	verifications []verification.Verification,
	registry *versioning.Registry,
) (resolvedVersion, error) {
	repoResolver, err := r.Resolver.RepositoryResolver(ctx, resolveOpts)
	if err != nil {
		status.MarkNotReady(r.GetEventRecorder(), component, v1alpha1.GetRepositoryFailedReason, err.Error())

		return resolvedVersion{}, fmt.Errorf("failed to create repository resolver: %w", err)
	}

	cvRepo, err := repoResolver.GetComponentVersionRepositoryForComponent(ctx, component.Spec.Component, "")
	if err != nil {
		status.MarkNotReady(r.GetEventRecorder(), component, v1alpha1.GetRepositoryFailedReason, err.Error())

		return resolvedVersion{}, fmt.Errorf("failed to get repository for component %s: %w", component.Spec.Component, err)
	}

	version, err := r.DetermineEffectiveVersionFromRepo(ctx, component, cvRepo, registry)
	if err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.CheckVersionFailedReason, err.Error())

		return resolvedVersion{}, fmt.Errorf("failed to determine effective version: %w", err)
	}

	var notSafelyDigestibleErr error
	desc, err := r.Resolver.GetComponentVersion(ctx, resolveOpts,
		resolution.Verification{Verifications: verifications},
		component.Spec.Component, version)
	switch {
	case errors.Is(err, resolution.ErrNotSafelyDigestible):
		notSafelyDigestibleErr = err
	case err != nil:
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return resolvedVersion{}, fmt.Errorf("failed to get component version: %w", err)
	}

	if err := validateResolvedDescriptor(desc, component.Spec.Component); err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.GetComponentVersionFailedReason, err.Error())

		return resolvedVersion{}, err
	}

	return resolvedVersion{
		desc:                   desc,
		version:                version,
		notSafelyDigestibleErr: notSafelyDigestibleErr,
	}, nil
}

func (r *Reconciler) reconcileDelete(ctx context.Context, component *v1alpha1.Component) error {
	// The component should only be deleted if no resource exists that references that component.
	resourceList := &v1alpha1.ResourceList{}
	if err := r.List(ctx, resourceList, &client.ListOptions{
		Namespace: component.GetNamespace(),
		FieldSelector: fields.OneTermEqualSelector(
			resourceIndex,
			client.ObjectKeyFromObject(component).Name,
		),
	}); err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.DeletionFailedReason, err.Error())

		return fmt.Errorf("failed to list resource: %w", err)
	}

	if len(resourceList.Items) > 0 {
		var names []string
		for _, res := range resourceList.Items {
			names = append(names, fmt.Sprintf("%s/%s", res.Namespace, res.Name))
		}

		msg := fmt.Sprintf(
			"component cannot be removed as resources are still referencing it: %s",
			strings.Join(names, ","),
		)
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.DeletionFailedReason, msg)

		return errors.New(msg)
	}

	// The component should only be deleted if no same-namespace discovery
	// exists that references that component.
	discoveryList := &v1alpha1.DiscoveryList{}
	if err := r.List(ctx, discoveryList, &client.ListOptions{
		Namespace: component.GetNamespace(),
		FieldSelector: fields.OneTermEqualSelector(
			discoveryIndex,
			client.ObjectKeyFromObject(component).Name,
		),
	}); err != nil {
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.DeletionFailedReason, err.Error())

		return fmt.Errorf("failed to list discoveries: %w", err)
	}

	if len(discoveryList.Items) > 0 {
		var names []string
		for _, d := range discoveryList.Items {
			names = append(names, fmt.Sprintf("%s/%s", d.Namespace, d.Name))
		}

		msg := fmt.Sprintf(
			"component cannot be removed as discoveries are still referencing it: %s",
			strings.Join(names, ","),
		)
		status.MarkNotReady(r.EventRecorder, component, v1alpha1.DeletionFailedReason, msg)

		return errors.New(msg)
	}

	patch := client.MergeFrom(component.DeepCopy())
	if updated := controllerutil.RemoveFinalizer(component, v1alpha1.ComponentFinalizer); updated {
		if err := r.Patch(ctx, component, patch); err != nil {
			status.MarkNotReady(r.EventRecorder, component, v1alpha1.DeletionFailedReason, err.Error())

			return fmt.Errorf("failed to remove finalizer: %w", err)
		}

		return nil
	}

	status.MarkNotReady(
		r.EventRecorder,
		component,
		v1alpha1.DeletionFailedReason,
		"component is being deleted and still has existing finalizers",
	)

	return nil
}

func (r *Reconciler) DetermineEffectiveVersionFromRepo(ctx context.Context, component *v1alpha1.Component,
	repo repository.ComponentVersionRepository, registry *versioning.Registry,
) (string, error) {
	if registry == nil {
		registry = versioning.Default()
	}

	selector, err := component.Spec.EffectiveVersion()
	if err != nil {
		return "", reconcile.TerminalError(fmt.Errorf("invalid version selector: %w", err))
	}
	if selector.Alias != "" {
		return "", reconcile.TerminalError(fmt.Errorf("alias selector %q cannot be evaluated via version listing", selector.Alias))
	}

	filter, err := ocm.RegexpFilter(selector.Filter)
	if err != nil {
		return "", reconcile.TerminalError(fmt.Errorf("failed to parse regexp filter: %w", err))
	}

	// Fast path: if Constraint is a single literal version valid in the
	// configured registry, skip the ListComponentVersions call. Any not-found
	// error will be surfaced by the subsequent GetComponentVersion call.
	if !strings.ContainsAny(selector.Constraint, versionRangeChars) && registry.Valid(selector.Constraint) {
		if !filter(selector.Constraint) {
			return "", reconcile.TerminalError(fmt.Errorf("version %q does not match filter %q", selector.Constraint, selector.Filter))
		}
		return ocm.ApplyDowngradePolicy(registry, component, selector.Constraint)
	}

	versions, err := repo.ListComponentVersions(ctx, component.Spec.Component)
	if err != nil {
		return "", fmt.Errorf("failed to list versions: %w", err)
	}
	if len(versions) == 0 {
		return "", fmt.Errorf("component %s not found in repository", component.Spec.Component)
	}
	latestVersion, err := ocm.GetLatestValidVersion(ctx, registry, versions, selector.Constraint, filter)
	if err != nil {
		return "", fmt.Errorf("failed to get valid latest version: %w", err)
	}

	return ocm.ApplyDowngradePolicy(registry, component, latestVersion)
}

// validateAliasAgainstRegistry rejects aliases that are valid versions under
// the effective versioning registry. The error is non-terminal so correcting a
// versioning ConfigMap recovers on retry without modifying the Component spec.
func validateAliasAgainstRegistry(registry *versioning.Registry, alias string) error {
	if registry == nil {
		registry = versioning.Default()
	}
	if registry.Valid(alias) {
		return fmt.Errorf("alias %q is a valid version under the configured versioning schemes; use spec.version.constraint instead", alias)
	}
	return nil
}

// validateResolvedDescriptor ensures the fetched descriptor belongs to the
// requested component and carries a non-empty version. Neither OCI tag lookups
// nor signature verification verify that desc.Component.Name matches the
// requested component, so this guards against cross-component tag substitution.
func validateResolvedDescriptor(desc *descriptor.Descriptor, expectedComponent string) error {
	if desc == nil {
		return errors.New("resolved component descriptor is nil")
	}
	if desc.Component.Name != expectedComponent {
		return fmt.Errorf("resolved component descriptor has name %q, expected %q", desc.Component.Name, expectedComponent)
	}
	if desc.Component.Version == "" {
		return fmt.Errorf("resolved component descriptor for %q has an empty version", expectedComponent)
	}
	return nil
}

// checkResolvedAliasVersion verifies that the concrete version resolved from an
// alias is valid under the configured versioning registry and satisfies the
// component's downgrade policy.
func checkResolvedAliasVersion(registry *versioning.Registry, component *v1alpha1.Component, alias, resolvedVersion string) (string, error) {
	if registry == nil {
		registry = versioning.Default()
	}
	if !registry.Valid(resolvedVersion) {
		return "", fmt.Errorf("alias %q resolved to version %q which is not valid under the configured versioning schemes", alias, resolvedVersion)
	}
	return ocm.ApplyDowngradePolicy(registry, component, resolvedVersion)
}
