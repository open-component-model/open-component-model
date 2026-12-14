package ocm_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
)

const ownNamespace = "team-a"

// serviceAccounts counts the lookups of service accounts, which all exist.
type serviceAccounts struct {
	client.Reader
	lookups int
}

func (s *serviceAccounts) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	s.lookups++

	return nil
}

// reviews records what is reviewed as "verb resource namespace/name" and allows none of it.
type reviews struct {
	client.Writer
	reviewed []string
}

func (r *reviews) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	attrs := obj.(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
	resource := attrs.Resource
	if attrs.Group != "" {
		resource += "." + attrs.Group
	}
	r.reviewed = append(r.reviewed, attrs.Verb+" "+resource+" "+attrs.Namespace+"/"+attrs.Name)

	return nil
}

func component(configs ...v1alpha1.OCMConfiguration) *v1alpha1.Component {
	return &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Namespace: ownNamespace, Name: "component"},
		Spec:       v1alpha1.ComponentSpec{ServiceAccountName: "reader", OCMConfig: configs},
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
		name     string
		configs  []v1alpha1.OCMConfiguration
		reviewed []string
		lookups  int
		err      string
	}{
		{
			name:    "trusts its own namespace without looking up the service account",
			configs: []v1alpha1.OCMConfiguration{config("Secret", ""), config("Secret", ownNamespace)},
		},
		{
			name: "reviews a get of what another namespace holds",
			configs: []v1alpha1.OCMConfiguration{
				config("Secret", ownNamespace), config("Secret", "team-b"), config("ConfigMap", "team-b"),
				config(v1alpha1.KindRepository, "team-b"),
			},
			reviewed: []string{
				"get secrets team-b/creds", "get configmaps team-b/creds",
				"get repositories.delivery.ocm.software team-b/creds",
			},
			lookups: 1,
			err:     `secrets "creds" is forbidden: service account team-a/reader may not get it in namespace team-b`,
		},
		{
			name:    "rejects a kind that is no OCM configuration",
			configs: []v1alpha1.OCMConfiguration{config("Secret", "team-b"), config("Pod", "team-b")},
			err:     "unsupported reference kind: Pod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			accounts := &serviceAccounts{}
			recorded := &reviews{}

			err := ocm.AuthorizeConfigs(t.Context(), serviceaccount.NewAuthorizer(accounts, recorded), component(), tt.configs)

			if tt.err == "" {
				r.NoError(err)
			} else {
				r.ErrorContains(err, tt.err)
			}
			r.Equal(tt.reviewed, recorded.reviewed)
			r.Equal(tt.lookups, accounts.lookups)
		})
	}
}

func TestGetAuthorizedEffectiveConfig(t *testing.T) {
	t.Run("reviews a Secret of the spec once", func(t *testing.T) {
		r := require.New(t)
		recorded := &reviews{}
		authorizer := serviceaccount.NewAuthorizer(&serviceAccounts{}, recorded)

		// Without a client, as Secrets are not read to resolve the configuration.
		_, err := ocm.GetAuthorizedEffectiveConfig(t.Context(), nil, authorizer, component(config("Secret", "team-b")), nil)

		r.ErrorContains(err, `secrets "creds" is forbidden`)
		r.Equal([]string{"get secrets team-b/creds"}, recorded.reviewed)
	})

	t.Run("reviews an OCM object of the spec before reading it", func(t *testing.T) {
		r := require.New(t)
		recorded := &reviews{}
		authorizer := serviceaccount.NewAuthorizer(&serviceAccounts{}, recorded)

		// Without a client, as reading the Repository would panic.
		_, err := ocm.GetAuthorizedEffectiveConfig(t.Context(), nil, authorizer, component(config(v1alpha1.KindRepository, "team-b")), nil)

		r.ErrorContains(err, `repositories.delivery.ocm.software "creds" is forbidden`)
		r.Equal([]string{"get repositories.delivery.ocm.software team-b/creds"}, recorded.reviewed)
	})
}
