package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/dispatch"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// The dispatcher role: the workers that have the scanner services scan and commit what
// they report.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleDispatcher, Name: "dispatcher", New: dispatch.New})
}
