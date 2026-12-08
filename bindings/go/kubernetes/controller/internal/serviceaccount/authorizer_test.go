package serviceaccount

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	namespace = "team-a"
	reader    = "reader"
)

// serviceAccounts counts the lookups of the only service account that exists.
type serviceAccounts struct {
	client.Reader
	existing string
	lookups  int
}

func (s *serviceAccounts) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	s.lookups++
	if key.Name != s.existing {
		return apierrors.NewNotFound(corev1.Resource("serviceaccounts"), key.Name)
	}

	return nil
}

// reviews records the namespaces of the reviewed objects and allows none of them, unless allowed is set.
type reviews struct {
	client.Writer
	namespaces      []string
	allowed         bool
	evaluationError string
	err             error
}

func (r *reviews) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	review := obj.(*authorizationv1.SubjectAccessReview)
	r.namespaces = append(r.namespaces, review.Spec.ResourceAttributes.Namespace)
	review.Status.Allowed = r.allowed
	review.Status.EvaluationError = r.evaluationError

	return r.err
}

// subject is an object of namespace that names the service account.
type subject string

func (subject) GetNamespace() string { return namespace }

func (s subject) GetServiceAccountName() string { return string(s) }

func secret(namespace, name string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Verb: "get", Resource: "secrets", Namespace: namespace, Name: name}
}

func TestAuthorize(t *testing.T) {
	tests := []struct {
		name           string
		serviceAccount string
		requests       []authorizationv1.ResourceAttributes
		reviewed       []string
		lookups        int
		err            string
	}{
		{
			name:           "reviews nothing without looking up the service account",
			serviceAccount: "missing",
		},
		{
			name:           "reviews a request once, its own namespace included",
			serviceAccount: reader,
			requests:       []authorizationv1.ResourceAttributes{secret(namespace, "creds"), secret("team-b", "creds"), secret("team-b", "creds")},
			reviewed:       []string{namespace, "team-b"},
			lookups:        1,
			err:            `secrets "creds" is forbidden: service account team-a/reader may not get it in namespace team-b`,
		},
		{
			name:           "reviews cluster-wide without a namespace",
			serviceAccount: reader,
			requests:       []authorizationv1.ResourceAttributes{{Verb: "watch", Resource: "namespaces"}},
			reviewed:       []string{""},
			lookups:        1,
			err:            "service account team-a/reader may not watch it cluster-wide",
		},
		{
			name:     "does not review for a missing default service account",
			requests: []authorizationv1.ResourceAttributes{secret("team-b", "creds")},
			lookups:  1,
			err:      `serviceaccounts "default" not found`,
		},
		{
			name:           "does not review for a missing service account",
			serviceAccount: "missing",
			requests:       []authorizationv1.ResourceAttributes{secret("team-b", "creds")},
			lookups:        1,
			err:            `serviceaccounts "missing" not found`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			accounts := &serviceAccounts{existing: reader}
			recorded := &reviews{}
			authorizer := NewAuthorizer(accounts, recorded)

			err := authorizer.Authorize(t.Context(), subject(tt.serviceAccount), tt.requests)

			if tt.err == "" {
				r.NoError(err)
			} else {
				r.ErrorContains(err, tt.err)
			}
			r.Equal(tt.reviewed, recorded.namespaces)
			r.Equal(tt.lookups, accounts.lookups)
		})
	}
}

func TestAuthorizeReviewsTheDefaultServiceAccountWithoutOne(t *testing.T) {
	r := require.New(t)
	recorded := &reviews{}
	authorizer := NewAuthorizer(&serviceAccounts{existing: DefaultName}, recorded)

	err := authorizer.Authorize(t.Context(), subject(""), []authorizationv1.ResourceAttributes{secret("team-b", "creds")})

	r.True(apierrors.IsForbidden(err))
	r.ErrorContains(err, "service account team-a/default may not get it in namespace team-b")
	r.Equal([]string{"team-b"}, recorded.namespaces)
}

func TestAuthorizeReportsEvaluationErrors(t *testing.T) {
	r := require.New(t)
	recorded := &reviews{evaluationError: "webhook unavailable"}
	authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, recorded)

	err := authorizer.Authorize(t.Context(), subject(reader), []authorizationv1.ResourceAttributes{secret("team-b", "creds")})

	r.ErrorContains(err, `failed to evaluate whether service account team-a/reader may get secrets "creds" in namespace team-b: webhook unavailable`)
	r.False(apierrors.IsForbidden(err), "a review that was not evaluated is no missing permission")
}

// observedReviews returns the number of reviews measured for controller, keyed by "verb resource result".
func observedReviews(t *testing.T, controller string) map[string]uint64 {
	t.Helper()

	registry := prometheus.NewRegistry()
	MustRegisterMetrics(registry)
	families, err := registry.Gather()
	require.NoError(t, err)

	observed := map[string]uint64{}
	for _, family := range families {
		require.Equal(t, "ocm_system_ocm_k8s_toolkit_access_review_duration_seconds", family.GetName())
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["controller"] == controller {
				observed[labels["verb"]+" "+labels["resource"]+" "+labels["result"]] = metric.GetHistogram().GetSampleCount()
			}
		}
	}

	return observed
}

func TestAuthorizeMeasuresReviews(t *testing.T) {
	// The histogram is shared by the package, so earlier tests and runs must not count.
	reviewDuration.Reset()
	t.Cleanup(reviewDuration.Reset)

	deployment := authorizationv1.ResourceAttributes{Verb: "get", Group: "apps", Resource: "deployments", Namespace: "team-b", Name: "a"}

	tests := []struct {
		name     string
		reviews  *reviews
		observed map[string]uint64
	}{
		{name: "allowed", reviews: &reviews{allowed: true}, observed: map[string]uint64{"get secrets allowed": 2, "get deployments.apps allowed": 1}},
		{name: "denied", reviews: &reviews{}, observed: map[string]uint64{"get secrets denied": 2, "get deployments.apps denied": 1}},
		{name: "not evaluated", reviews: &reviews{evaluationError: "webhook unavailable"}, observed: map[string]uint64{"get secrets error": 2, "get deployments.apps error": 1}},
		{name: "allowed despite an evaluation error", reviews: &reviews{allowed: true, evaluationError: "webhook unavailable"}, observed: map[string]uint64{"get secrets allowed": 2, "get deployments.apps allowed": 1}},
		{name: "failed", reviews: &reviews{err: errors.New("connection refused")}, observed: map[string]uint64{"get secrets error": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, tt.reviews, WithControllerName(t.Name()))

			// A request is reviewed once, so it is not measured twice.
			err := authorizer.Authorize(t.Context(), subject(reader), []authorizationv1.ResourceAttributes{
				secret("team-b", "a"), secret("team-b", "a"), secret("team-b", "b"), deployment,
			})

			if tt.reviews.allowed {
				r.NoError(err)
			} else {
				r.Error(err)
			}
			r.Equal(tt.observed, observedReviews(t, t.Name()))
		})
	}

	t.Run("without a controller name", func(t *testing.T) {
		r := require.New(t)
		authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, &reviews{allowed: true})

		r.NoError(authorizer.Authorize(t.Context(), subject(reader), []authorizationv1.ResourceAttributes{secret("team-b", "creds")}))

		r.Equal(map[string]uint64{"get secrets allowed": 1}, observedReviews(t, "unknown"))
	})
}

func TestDescribe(t *testing.T) {
	tests := []struct {
		name    string
		request authorizationv1.ResourceAttributes
		want    string
	}{
		{
			name:    "an object",
			request: authorizationv1.ResourceAttributes{Verb: "get", Resource: "secrets", Namespace: "team-b", Name: "creds"},
			want:    `get secrets "creds" in namespace team-b`,
		},
		{
			name:    "an object of a group",
			request: authorizationv1.ResourceAttributes{Verb: "get", Group: "apps", Resource: "deployments", Namespace: "team-b", Name: "a"},
			want:    `get deployments.apps "a" in namespace team-b`,
		},
		{
			name:    "every object of a namespace",
			request: authorizationv1.ResourceAttributes{Verb: "list", Resource: "secrets", Namespace: "team-b"},
			want:    "list secrets in namespace team-b",
		},
		{
			name:    "every object of the cluster",
			request: authorizationv1.ResourceAttributes{Verb: "watch", Resource: "namespaces"},
			want:    "watch namespaces cluster-wide",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, describe(tt.request))
		})
	}
}
