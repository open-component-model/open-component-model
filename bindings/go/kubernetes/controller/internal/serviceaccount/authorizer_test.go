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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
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

func component(serviceAccount string, configs ...v1alpha1.OCMConfiguration) *v1alpha1.Component {
	return &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "component"},
		Spec:       v1alpha1.ComponentSpec{ServiceAccountName: serviceAccount, OCMConfig: configs},
	}
}

func config(kind, namespace string) v1alpha1.OCMConfiguration {
	return v1alpha1.OCMConfiguration{
		NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
			APIVersion: v1alpha1.GroupVersion.String(), Kind: kind, Name: "creds", Namespace: namespace,
		},
	}
}

func TestAuthorizeConfigs(t *testing.T) {
	tests := []struct {
		name           string
		serviceAccount string
		configs        []v1alpha1.OCMConfiguration
		reviewed       []string
		lookups        int
		err            string
	}{
		{
			name:           "trusts its own namespace without looking up the service account",
			serviceAccount: reader,
			configs:        []v1alpha1.OCMConfiguration{config("Secret", ""), config("Secret", namespace)},
		},
		{
			name:           "trusts its own namespace even if the service account is missing",
			serviceAccount: "missing",
			configs:        []v1alpha1.OCMConfiguration{config("Secret", namespace)},
		},
		{
			name:           "reviews another namespace only, and once",
			serviceAccount: reader,
			configs:        []v1alpha1.OCMConfiguration{config("Secret", namespace), config("Secret", "team-b"), config("Secret", "team-b")},
			reviewed:       []string{"team-b"},
			lookups:        1,
			err:            "service account team-a/reader may not get it in namespace team-b",
		},
		{
			name:    "does not review for a missing default service account",
			configs: []v1alpha1.OCMConfiguration{config("Secret", "team-b")},
			lookups: 1,
			err:     `serviceaccounts "default" not found`,
		},
		{
			name:           "rejects a kind that is no OCM configuration",
			serviceAccount: reader,
			configs:        []v1alpha1.OCMConfiguration{config("Pod", "team-b")},
			err:            "unsupported reference kind: Pod",
		},
		{
			name:           "does not review for a missing service account",
			serviceAccount: "missing",
			configs:        []v1alpha1.OCMConfiguration{config("Secret", "team-b")},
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

			err := authorizer.AuthorizeConfigs(t.Context(), component(tt.serviceAccount), tt.configs)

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

func TestAuthorizeConfigsReviewsTheDefaultServiceAccountWithoutOne(t *testing.T) {
	r := require.New(t)
	recorded := &reviews{}
	authorizer := NewAuthorizer(&serviceAccounts{existing: DefaultName}, recorded)

	err := authorizer.AuthorizeConfigs(t.Context(), component(""), []v1alpha1.OCMConfiguration{config("Secret", ""), config("Secret", "team-b")})

	r.ErrorContains(err, "service account team-a/default may not get it in namespace team-b")
	r.Equal([]string{"team-b"}, recorded.namespaces)
}

func TestAuthorizeConfigsReportsEvaluationErrors(t *testing.T) {
	r := require.New(t)
	recorded := &reviews{evaluationError: "webhook unavailable"}
	authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, recorded)

	err := authorizer.AuthorizeConfigs(t.Context(), component(reader), []v1alpha1.OCMConfiguration{config("Secret", "team-b")})

	r.ErrorContains(err, `failed to evaluate whether service account team-a/reader may get secrets "creds" in namespace team-b: webhook unavailable`)
	r.False(apierrors.IsForbidden(err), "a review that was not evaluated is no missing permission")
}

func TestAuthorizeReviewsEveryAccessOnce(t *testing.T) {
	r := require.New(t)
	recorded := &reviews{}
	authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, recorded)
	list := Access{Verb: "list", Resource: corev1.Resource("configmaps"), Namespace: namespace}
	watch := Access{Verb: "watch", Resource: corev1.Resource("configmaps"), Namespace: namespace}

	err := authorizer.Authorize(t.Context(), component(reader), []Access{list, watch, list, watch})

	r.True(apierrors.IsForbidden(err), "the own namespace is reviewed like any other")
	r.ErrorContains(err, "may not list it in namespace team-a")
	r.ErrorContains(err, "may not watch it in namespace team-a")
	r.Equal([]string{namespace, namespace}, recorded.namespaces)
}

func TestEffectiveConfig(t *testing.T) {
	t.Run("reviews a Secret of the spec once", func(t *testing.T) {
		r := require.New(t)
		recorded := &reviews{}
		authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, recorded)

		// Without a client, as Secrets are not read to resolve the configuration.
		_, err := authorizer.EffectiveConfig(t.Context(), nil, component(reader, config("Secret", "team-b")), nil)

		r.ErrorContains(err, `secrets "creds" is forbidden`)
		r.Equal([]string{"team-b"}, recorded.namespaces)
	})

	t.Run("reviews an OCM object of the spec before reading it", func(t *testing.T) {
		r := require.New(t)
		recorded := &reviews{}
		authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, recorded)

		// Without a client, as reading the Repository would panic.
		_, err := authorizer.EffectiveConfig(t.Context(), nil, component(reader, config(v1alpha1.KindRepository, "team-b")), nil)

		r.ErrorContains(err, `repositories.delivery.ocm.software "creds" is forbidden`)
		r.Equal([]string{"team-b"}, recorded.namespaces)
	})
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

	foreign := func(kind, name string) v1alpha1.OCMConfiguration {
		cfg := config(kind, "team-b")
		cfg.Name = name

		return cfg
	}

	tests := []struct {
		name     string
		reviews  *reviews
		observed map[string]uint64
	}{
		{name: "allowed", reviews: &reviews{allowed: true}, observed: map[string]uint64{"get secrets allowed": 2, "get repositories.delivery.ocm.software allowed": 1}},
		{name: "denied", reviews: &reviews{}, observed: map[string]uint64{"get secrets denied": 2, "get repositories.delivery.ocm.software denied": 1}},
		{name: "not evaluated", reviews: &reviews{evaluationError: "webhook unavailable"}, observed: map[string]uint64{"get secrets error": 2, "get repositories.delivery.ocm.software error": 1}},
		{name: "allowed despite an evaluation error", reviews: &reviews{allowed: true, evaluationError: "webhook unavailable"}, observed: map[string]uint64{"get secrets allowed": 2, "get repositories.delivery.ocm.software allowed": 1}},
		{name: "failed", reviews: &reviews{err: errors.New("connection refused")}, observed: map[string]uint64{"get secrets error": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, tt.reviews, WithName(t.Name()))

			// The own namespace is not reviewed and a reference is reviewed once, so neither is measured twice.
			err := authorizer.AuthorizeConfigs(t.Context(), component(reader), []v1alpha1.OCMConfiguration{
				config("Secret", namespace),
				foreign("Secret", "a"), foreign("Secret", "a"), foreign("Secret", "b"),
				foreign(v1alpha1.KindRepository, "a"),
			})

			if tt.reviews.allowed {
				r.NoError(err)
			} else {
				r.Error(err)
			}
			r.Equal(tt.observed, observedReviews(t, t.Name()))
		})
	}

	t.Run("of a namespace", func(t *testing.T) {
		r := require.New(t)
		authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, &reviews{}, WithName(t.Name()))

		configMaps := corev1.Resource("configmaps")
		err := authorizer.Authorize(t.Context(), component(reader), []Access{
			{Verb: "list", Resource: configMaps, Namespace: namespace}, {Verb: "watch", Resource: configMaps, Namespace: namespace},
		})

		r.Error(err)
		r.Equal(map[string]uint64{"list configmaps denied": 1, "watch configmaps denied": 1}, observedReviews(t, t.Name()))
	})

	t.Run("without a name", func(t *testing.T) {
		r := require.New(t)
		authorizer := NewAuthorizer(&serviceAccounts{existing: reader}, &reviews{allowed: true})

		r.NoError(authorizer.AuthorizeConfigs(t.Context(), component(reader), []v1alpha1.OCMConfiguration{config("Secret", "team-b")}))

		r.Equal(map[string]uint64{"get secrets allowed": 1}, observedReviews(t, "unknown"))
	})
}

func TestAccessString(t *testing.T) {
	secrets := corev1.Resource("secrets")
	tests := []struct {
		name   string
		access Access
		want   string
	}{
		{name: "an object", access: Access{Verb: "get", Resource: secrets, Namespace: "team-b", Name: "creds"}, want: `get secrets "creds" in namespace team-b`},
		{name: "every object of a namespace", access: Access{Verb: "list", Resource: secrets, Namespace: "team-b"}, want: "list secrets in namespace team-b"},
		{name: "every object of the cluster", access: Access{Verb: "watch", Resource: corev1.Resource("namespaces")}, want: "watch namespaces cluster-wide"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.access.String())
		})
	}
}
