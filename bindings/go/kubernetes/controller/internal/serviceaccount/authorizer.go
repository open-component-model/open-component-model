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
)

// DefaultName is the name of the default service account in a namespace.
const DefaultName = "default"

// Username returns the user the API server authenticates the service account name of namespace as.
func Username(namespace, name string) string {
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name)
}

// groups returns the groups the API server authenticates a service account of namespace with.
func groups(namespace string) []string {
	return []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}
}

// Subject is an object that acts with the permissions of a service account in its namespace.
type Subject interface {
	GetNamespace() string
	GetServiceAccountName() string
}

// NameOrDefault returns the name of the service account obj acts as: the one it names, or DefaultName if it names none.
func NameOrDefault(obj Subject) string {
	if name := obj.GetServiceAccountName(); name != "" {
		return name
	}

	return DefaultName
}

// Authorizer reviews what the service account of an object may access. An object that names none is reviewed as the
// default service account of its namespace.
type Authorizer struct {
	// reader reads service accounts uncached to avoid a cluster-wide informer for them.
	reader client.Reader
	// reviews creates the SubjectAccessReviews. Unlike a SelfSubjectAccessReview the subject is given so
	// no impersonation is needed.
	reviews client.Writer
	// controller is the controller label of the metrics.
	controller string
}

// Option configures an Authorizer.
type Option func(*Authorizer)

// WithControllerName names the controller the Authorizer reviews for in its metrics. Use the name controller-runtime
// gives the controller, which is the lowercase kind, so that the metrics of both can be joined.
func WithControllerName(name string) Option {
	return func(a *Authorizer) {
		a.controller = name
	}
}

// NewAuthorizer returns an Authorizer that looks up service accounts with reader and creates its SubjectAccessReviews
// with reviews.
func NewAuthorizer(reader client.Reader, reviews client.Writer, opts ...Option) *Authorizer {
	a := &Authorizer{reader: reader, reviews: reviews, controller: "unknown"}
	for _, opt := range opts {
		opt(a)
	}

	return a
}

// AccessRequest is what a service account is to be allowed: Verb on the object Name of Resource in Namespace. An empty
// Name means every object of the resource, an empty Namespace cluster-wide.
type AccessRequest struct {
	Verb      string
	Resource  schema.GroupResource
	Namespace string
	Name      string
}

// scope returns where the verb is needed, as an error message says it.
func (r AccessRequest) scope() string {
	if r.Namespace == "" {
		return "cluster-wide"
	}

	return "in namespace " + r.Namespace
}

// String returns the request as an error message says it, as in `get secrets "creds" in namespace team-b`.
func (r AccessRequest) String() string {
	if r.Name == "" {
		return fmt.Sprintf("%s %s %s", r.Verb, r.Resource, r.scope())
	}

	return fmt.Sprintf("%s %s %q %s", r.Verb, r.Resource, r.Name, r.scope())
}

// Authorize returns a Forbidden error for every one of requests that the service account of obj is denied. It asks the
// API server with a SubjectAccessReview for each, as a SelfSubjectAccessReview would review the controller. The
// service account is only looked up if there is something to review.
func (a *Authorizer) Authorize(ctx context.Context, obj Subject, requests []AccessRequest) error {
	if len(requests) == 0 {
		return nil
	}

	// A review of a missing service account could still be allowed through the groups of its namespace.
	sa := client.ObjectKey{Namespace: obj.GetNamespace(), Name: NameOrDefault(obj)}
	if err := a.reader.Get(ctx, sa, &corev1.ServiceAccount{}); err != nil {
		return fmt.Errorf("failed to get service account %s: %w", sa, err)
	}

	var errs []error
	// Several objects may lead to the same request.
	reviewed := make(map[AccessRequest]bool, len(requests))
	for _, request := range requests {
		if reviewed[request] {
			continue
		}
		reviewed[request] = true

		review := newReview(sa, request)
		start := time.Now()
		err := a.reviews.Create(ctx, review)
		result := resultOf(review, err)
		reviewDuration.WithLabelValues(a.controller, request.Verb, request.Resource.String(), string(result)).
			Observe(time.Since(start).Seconds())
		if err != nil {
			return fmt.Errorf("failed to review whether service account %s may %s: %w", sa, request, err)
		}

		switch result {
		case resultError:
			// A review that could not be evaluated is no denial, so granting access would not help.
			errs = append(errs, fmt.Errorf("failed to evaluate whether service account %s may %s: %s",
				sa, request, review.Status.EvaluationError))
		case resultDenied:
			errs = append(errs, apierrors.NewForbidden(request.Resource, request.Name, fmt.Errorf(
				"service account %s may not %s it %s", sa, request.Verb, request.scope())))
		}
	}

	return errors.Join(errs...)
}

// newReview returns the SubjectAccessReview of request for the service account sa.
func newReview(sa client.ObjectKey, request AccessRequest) *authorizationv1.SubjectAccessReview {
	return &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   Username(sa.Namespace, sa.Name),
			Groups: groups(sa.Namespace),
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: request.Namespace,
				Verb:      request.Verb,
				Group:     request.Resource.Group,
				Resource:  request.Resource.Resource,
				Name:      request.Name,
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
