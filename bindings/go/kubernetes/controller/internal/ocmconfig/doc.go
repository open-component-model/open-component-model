// Package ocmconfig reads the OCM configuration files a process is started with.
//
// Every binary below kubernetes/controller reads its --ocm-config files with this
// package: the controller manager, and the Open Delivery Gear binaries that run without
// any Kubernetes API (the scanner services, for example).
//
// The package must stay free of Kubernetes: it imports no k8s.io or controller-runtime
// package, and no package that does, which rules out the plugin manager setup and the
// helm binding of ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup.
// A Go binary links every package it imports, used or not: one such import here would
// put several hundred packages into every binary that only wants to read a file.
package ocmconfig
