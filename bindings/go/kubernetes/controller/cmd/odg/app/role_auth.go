package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// Authentication belongs to the api role: it serves the login routes and guards every
// route of every part of that role.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleAPI, Name: "auth", New: auth.New})
}
