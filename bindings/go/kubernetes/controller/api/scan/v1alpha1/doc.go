// Package v1alpha1 contains the types of the API group scan.delivery.ocm.software: the
// read-only view of the Open Delivery Gear service for kubectl.
//
// The types are served by the aggregated API server odg-apiserver straight from the
// /api/v2 contract of the service. They are no custom resources: nothing is stored in
// etcd, nothing can be written, and nothing can be watched. Every kind therefore has
// metadata and a status, and no spec. metadata.resourceVersion is always empty.
//
// ResourceReport is namespaced: the reports of a namespace are those of the scan
// policies whose tenant is "<cluster id>/<namespace>", which are the policies the
// ScanPolicy objects of that namespace are mirrored as. Kubernetes RBAC on
// resourcereports in a namespace decides who reads them.
//
// ScanTask, Scanner and Operation are cluster-scoped and show the service as a whole,
// not one namespace: the queue, the scanners and the long-running work of the service.
// Access to them is for those who operate the service, not for the users of a namespace.
//
// The generated OpenAPI definitions are in the package openapi below this one.
//
// +kubebuilder:object:generate=true
// +kubebuilder:skip
// +k8s:openapi-gen=true
// +k8s:openapi-model-package=software.ocm.delivery.scan.v1alpha1
// +groupName=scan.delivery.ocm.software
package v1alpha1
