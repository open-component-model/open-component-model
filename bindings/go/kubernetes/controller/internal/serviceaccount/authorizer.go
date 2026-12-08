// Package serviceaccount authorizes the objects a reconciliation reads or watches on behalf of an OCM object against the
// service account of that object, so the controller's own cluster-wide permissions do not reach across namespaces.
package serviceaccount

import (
	"context"
	"errors"
	"fmt"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
)

// DefaultName is the name of the default service account in a namespace.
const DefaultName = "default"

// Name returns name, or DefaultName if it is empty.
func Name(name string) string {
	if name == "" {
		return DefaultName
	}

	return name
}

// Username returns the user the API server authenticates the service account name of namespace as.
func Username(namespace, name string) string {
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name)
}

// groups returns the groups the API server authenticates a service account of namespace with.
func groups(namespace string) []string {
	return []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}
}

// Subject is an OCM object that reads its configuration with the permissions of a service account in its namespace.
type Subject interface {
	v1alpha1.ConfigRefProvider
	GetServiceAccountName() string
}

// Authorizer reviews what the service account of an OCM object may read or watch. An object that names none is reviewed
// as the default service account of its namespace.
type Authorizer struct {
	// reader reads service accounts uncached to avoid a cluster-wide informer for them.
	reader client.Reader
	// reviews creates the SubjectAccessReviews. Unlike a SelfSubjectAccessReview the subject is given so
	// no impersonation is needed.
	reviews client.Writer
	// name is the controller label of the metrics.
	name string
}

// Option configures an Authorizer.
type Option func(*Authorizer)

// WithName names the controller the Authorizer reviews for in its metrics. Use the name controller-runtime gives the
// controller, which is the lowercase kind, so that the metrics of both can be joined.
func WithName(name string) Option {
	return func(a *Authorizer) {
		a.name = name
	}
}

// NewAuthorizer returns an Authorizer that looks up service accounts with reader and creates its SubjectAccessReviews
// with reviews.
func NewAuthorizer(reader client.Reader, reviews client.Writer, opts ...Option) *Authorizer {
	a := &Authorizer{reader: reader, reviews: reviews, name: "unknown"}
	for _, opt := range opts {
		opt(a)
	}

	return a
}

// Watch is a resource that is watched for drift in Namespace. An empty Namespace means cluster-scoped.
type Watch struct {
	Resource  schema.GroupResource
	Namespace string
}

// configResources are the resources of the kinds an OCM configuration may reference.
var configResources = map[string]schema.GroupResource{
	"Secret":                corev1.Resource("secrets"),
	"ConfigMap":             corev1.Resource("configmaps"),
	v1alpha1.KindRepository: v1alpha1.GroupVersion.WithResource("repositories").GroupResource(),
	v1alpha1.KindComponent:  v1alpha1.GroupVersion.WithResource("components").GroupResource(),
	v1alpha1.KindResource:   v1alpha1.GroupVersion.WithResource("resources").GroupResource(),
}

// EffectiveConfig returns the effective OCM configuration of obj, see ocm.GetEffectiveConfig. Resolving it reads the OCM
// objects obj references with the permissions of the controller, so these are authorized before. The Secrets and
// ConfigMaps it resolves to are authorized after.
func (a *Authorizer) EffectiveConfig(ctx context.Context, c client.Client, obj Subject, parent v1alpha1.ConfigRefProvider) ([]v1alpha1.OCMConfiguration, error) {
	var ocmObjects []v1alpha1.OCMConfiguration
	for _, config := range obj.GetSpecifiedOCMConfig() {
		if config.Kind != "Secret" && config.Kind != "ConfigMap" {
			ocmObjects = append(ocmObjects, config)
		}
	}
	if err := a.AuthorizeConfigs(ctx, obj, ocmObjects); err != nil {
		return nil, fmt.Errorf("failed to authorize ocm config: %w", err)
	}

	configs, err := ocm.GetEffectiveConfig(ctx, c, obj, parent)
	if err != nil {
		return nil, fmt.Errorf("failed to get effective config: %w", err)
	}

	if err := a.AuthorizeConfigs(ctx, obj, configs); err != nil {
		return nil, fmt.Errorf("failed to authorize effective ocm config: %w", err)
	}

	return configs, nil
}

// AuthorizeConfigs returns a Forbidden error for every referenced object the service account of obj can not GET.
// References into its own namespace, which an empty namespace means, are not reviewed.
func (a *Authorizer) AuthorizeConfigs(ctx context.Context, obj Subject, configs []v1alpha1.OCMConfiguration) error {
	var refs []reference
	for _, config := range configs {
		resource, ok := configResources[config.Kind]
		if !ok {
			return fmt.Errorf("unsupported reference kind: %s", config.Kind)
		}

		// The namespace is the trust boundary, as it is for a Pod that mounts a Secret: whoever creates obj could name
		// any service account of the namespace.
		if config.Namespace == "" || config.Namespace == obj.GetNamespace() {
			continue
		}
		refs = append(refs, reference{verb: "get", resource: resource, namespace: config.Namespace, name: config.Name})
	}

	return a.authorize(ctx, obj, refs)
}

// AuthorizeWatches returns a Forbidden error for every watch the service account of obj may not list and watch.
func (a *Authorizer) AuthorizeWatches(ctx context.Context, obj Subject, watches []Watch) error {
	verbs := []string{"list", "watch"}
	refs := make([]reference, 0, len(verbs)*len(watches))
	for _, watch := range watches {
		for _, verb := range verbs {
			refs = append(refs, reference{verb: verb, resource: watch.Resource, namespace: watch.Namespace})
		}
	}

	return a.authorize(ctx, obj, refs)
}

// reference is a verb the service account needs on the object name of resource in namespace. An empty name means every
// object of the resource, an empty namespace cluster-wide.
type reference struct {
	verb      string
	resource  schema.GroupResource
	namespace string
	name      string
}

// scope returns where the verb is needed, as an error message says it.
func (r reference) scope() string {
	if r.namespace == "" {
		return "cluster-wide"
	}

	return "in namespace " + r.namespace
}

// String returns the reference as an error message says it, as in `get secrets "creds" in namespace team-b`.
func (r reference) String() string {
	if r.name == "" {
		return fmt.Sprintf("%s %s %s", r.verb, r.resource, r.scope())
	}

	return fmt.Sprintf("%s %s %q %s", r.verb, r.resource, r.name, r.scope())
}

// authorize asks the API server with a SubjectAccessReview for each of refs, as a SelfSubjectAccessReview would
// review the controller. The service account is only looked up if there is something to review.
func (a *Authorizer) authorize(ctx context.Context, obj Subject, refs []reference) error {
	if len(refs) == 0 {
		return nil
	}

	// A review of a missing service account could still be allowed through the groups of its namespace.
	sa := client.ObjectKey{Namespace: obj.GetNamespace(), Name: Name(obj.GetServiceAccountName())}
	if err := a.reader.Get(ctx, sa, &corev1.ServiceAccount{}); err != nil {
		return fmt.Errorf("failed to get service account %s: %w", sa, err)
	}

	var errs []error
	// Several configurations may reference the same object.
	reviewed := make(map[reference]bool, len(refs))
	for _, ref := range refs {
		if reviewed[ref] {
			continue
		}
		reviewed[ref] = true

		review := newReview(sa, ref)
		start := time.Now()
		err := a.reviews.Create(ctx, review)
		result := resultOf(review, err)
		reviewDuration.WithLabelValues(a.name, ref.verb, ref.resource.String(), string(result)).
			Observe(time.Since(start).Seconds())
		if err != nil {
			return fmt.Errorf("failed to review whether service account %s may %s: %w", sa, ref, err)
		}

		switch result {
		case resultError:
			// A review that could not be evaluated is no denial, so granting access would not help.
			errs = append(errs, fmt.Errorf("failed to evaluate whether service account %s may %s: %s",
				sa, ref, review.Status.EvaluationError))
		case resultDenied:
			errs = append(errs, apierrors.NewForbidden(ref.resource, ref.name, fmt.Errorf(
				"service account %s may not %s it %s", sa, ref.verb, ref.scope())))
		}
	}

	return errors.Join(errs...)
}

// newReview returns the SubjectAccessReview of ref for the service account sa.
func newReview(sa client.ObjectKey, ref reference) *authorizationv1.SubjectAccessReview {
	return &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   Username(sa.Namespace, sa.Name),
			Groups: groups(sa.Namespace),
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ref.namespace,
				Verb:      ref.verb,
				Group:     ref.resource.Group,
				Resource:  ref.resource.Resource,
				Name:      ref.name,
			},
		},
	}
}

// reviewResult is what a review ended with.
type reviewResult string

const (
	resultAllowed reviewResult = "allowed"
	resultDenied  reviewResult = "denied"
	// resultError is a review that failed or that the API server could not evaluate, which is no denial.
	resultError reviewResult = "error"
)

// resultOf returns what review ended with, given the error of creating it. An allowed review stays allowed if one of
// several authorizers of the API server could not evaluate it.
func resultOf(review *authorizationv1.SubjectAccessReview, err error) reviewResult {
	switch {
	case err != nil:
		return resultError
	case review.Status.Allowed:
		return resultAllowed
	case review.Status.EvaluationError != "":
		return resultError
	default:
		return resultDenied
	}
}
