package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ui"
)

// The dashboard and its configuration script are served by the api role.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleAPI, Name: "ui", New: ui.New})
}
