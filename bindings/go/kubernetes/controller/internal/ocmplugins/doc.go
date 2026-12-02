// Package ocmplugins builds what a process needs to read OCM component versions and
// their resources: the plugin manager with the built-in plugins, the credential graph of
// its OCM configuration and the OCI blob cache.
//
// It serves the binaries below kubernetes/controller that run without any Kubernetes
// API: the Open Delivery Gear service and the scanner services. The controller manager
// builds on it as well, through
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup,
// which adds the one plugin that cannot live here.
//
// The package must stay free of Kubernetes: it imports no k8s.io or controller-runtime
// package, and no package that does. A Go binary links every package it imports, used
// or not, so one such import here would put several hundred packages into the service
// and into every scanner that resolves a secret. This rules out two plugins of the helm
// binding, which reach Helm's client stack and with it the Kubernetes client:
//
//   - the Helm digest processor (helm/digest). The controller needs it to verify
//     resources of access type helm; setup registers it. Nothing else uses digest
//     processors.
//   - the Helm resource repository (helm/repository/resource), which neither the
//     controller nor this package registers. A chart is therefore readable where it is
//     stored as a local blob or as an OCI artifact, not through the access type helm.
//
// Everything else the controller registers is registered by [NewPluginManager]. The
// credential types of the helm binding are known here too, from its specification
// package: a credential of a type nobody registered fails the credential graph, and one
// OCM configuration has to load in the controller and in the service alike.
package ocmplugins
