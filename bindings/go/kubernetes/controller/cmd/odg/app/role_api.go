package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiv2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// /api/v2, the central contract of the service, is served by the api role.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleAPI, Name: "apiv2", New: apiv2.New})
}
