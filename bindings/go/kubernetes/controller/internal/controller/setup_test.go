package controller_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	ctrl "sigs.k8s.io/controller-runtime"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/component"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/discovery"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/replication"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/repository"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/resource"
)

// A controller without an authorizer would read configuration from any namespace unreviewed, so it must not start.
func TestSetupWithManagerRequiresAnAuthorizer(t *testing.T) {
	reconcilers := map[string]interface {
		SetupWithManager(ctx context.Context, mgr ctrl.Manager, concurrency int) error
	}{
		"Repository":         &repository.Reconciler{},
		"Component":          &component.Reconciler{},
		"Resource":           &resource.Reconciler{},
		"Replication":        &replication.Reconciler{},
		"Discovery":          &discovery.Reconciler{},
		"NamespacedDeployer": &deployer.Reconciler{Namespaced: true},
	}
	for kind, reconciler := range reconcilers {
		t.Run(kind, func(t *testing.T) {
			require.ErrorContains(t, reconciler.SetupWithManager(t.Context(), nil, 1), "an authorizer is required")
		})
	}
}
