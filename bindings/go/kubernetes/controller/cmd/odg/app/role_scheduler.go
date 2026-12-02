package app

import (
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// The scheduler role: policy expansion, re-match waves, change feeds, summaries,
// maintenance and operations.
func init() {
	components = append(components, server.Registration{Role: odgv1alpha1.RoleScheduler, Name: "scheduler", New: scheduler.New})
}
