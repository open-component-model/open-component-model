package ocm

import (
	"context"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
)

// AuthorizedConfigRefProvider is an OCM object that reads its configuration with the permissions of a service account
// in its namespace.
type AuthorizedConfigRefProvider interface {
	v1alpha1.ConfigRefProvider
	serviceaccount.Subject
}

// configResources are the resources of the kinds an OCM configuration may reference.
var configResources = map[string]schema.GroupResource{
	"Secret":                corev1.Resource("secrets"),
	"ConfigMap":             corev1.Resource("configmaps"),
	v1alpha1.KindRepository: v1alpha1.GroupVersion.WithResource("repositories").GroupResource(),
	v1alpha1.KindComponent:  v1alpha1.GroupVersion.WithResource("components").GroupResource(),
	v1alpha1.KindResource:   v1alpha1.GroupVersion.WithResource("resources").GroupResource(),
}

// GetAuthorizedEffectiveConfig returns the effective OCM configuration of obj as GetEffectiveConfig does, and has
// authorizer review it for the service account of obj. Resolving it reads the OCM objects obj references with the
// permissions of the controller, so these are authorized before. The Secrets and ConfigMaps it resolves to are
// authorized after.
func GetAuthorizedEffectiveConfig(
	ctx context.Context,
	client ctrl.Client,
	authorizer *serviceaccount.Authorizer,
	obj AuthorizedConfigRefProvider,
	parent v1alpha1.ConfigRefProvider,
) ([]v1alpha1.OCMConfiguration, error) {
	var ocmObjects []v1alpha1.OCMConfiguration
	for _, config := range obj.GetSpecifiedOCMConfig() {
		if config.Kind != "Secret" && config.Kind != "ConfigMap" {
			ocmObjects = append(ocmObjects, config)
		}
	}
	if err := AuthorizeConfigs(ctx, authorizer, obj, ocmObjects); err != nil {
		return nil, fmt.Errorf("failed to authorize ocm config: %w", err)
	}

	configs, err := GetEffectiveConfig(ctx, client, obj, parent)
	if err != nil {
		return nil, fmt.Errorf("failed to get effective config: %w", err)
	}

	if err := AuthorizeConfigs(ctx, authorizer, obj, configs); err != nil {
		return nil, fmt.Errorf("failed to authorize effective ocm config: %w", err)
	}

	return configs, nil
}

// AuthorizeConfigs returns a Forbidden error for every referenced object the service account of obj can not GET.
// References into its own namespace, which an empty namespace means, are not reviewed.
func AuthorizeConfigs(ctx context.Context, authorizer *serviceaccount.Authorizer, obj serviceaccount.Subject, configs []v1alpha1.OCMConfiguration) error {
	var requests []authorizationv1.ResourceAttributes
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
		requests = append(requests, authorizationv1.ResourceAttributes{
			Verb: "get", Group: resource.Group, Resource: resource.Resource, Namespace: config.Namespace, Name: config.Name,
		})
	}

	return authorizer.Authorize(ctx, obj, requests)
}
