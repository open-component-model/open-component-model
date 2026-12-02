package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/legacy"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// The routes of odg-core, which the dashboard, odg-client and the Python extensions
// call, are served by the api role.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleAPI, Name: "legacy", New: legacy.New})
}
