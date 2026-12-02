// Package componentgraph resolves the complete transitive graph of component versions
// reachable from a root through component references (see Traverse).
//
// Traversal is not restricted to a single repository: each component identity is routed
// to a repository by the resolver following the configured resolver precedence (path
// matchers or deprecated fallback resolvers, with an optional high-priority root pattern
// and root-repository catch-all).
//
// It is the part of discovery that knows nothing of the Discovery custom resource. The
// evaluation engine of that resource
// (ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/discovery)
// filters and projects the graphs resolved here; the Open Delivery Gear service resolves
// the closure of a component version with it.
//
// The package must stay free of Kubernetes: it imports no k8s.io or controller-runtime
// package, and no package that does, which rules out the API types of the controller and
// its CEL environment. The service links this package and runs without any Kubernetes
// API.
package componentgraph
