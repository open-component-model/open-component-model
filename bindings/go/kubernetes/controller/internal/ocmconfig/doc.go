// Package ocmconfig reads the OCM configuration files a process is started with, and
// creates the temporary directory its filesystem.config names.
//
// Every binary below kubernetes/controller reads its --ocm-config files with this
// package: the controller manager, and the Open Delivery Gear binaries that run without
// any Kubernetes API (the service and the scanner services).
//
// The package must stay free of Kubernetes: it imports no k8s.io or controller-runtime
// package, and no package that does, which rules out the plugin manager setup and the
// helm binding of ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup.
// It imports no plugin either (those are built by
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins).
// A Go binary links every package it imports, used or not: one such import here would
// put several hundred packages into every binary that only wants to read a file.
package ocmconfig
