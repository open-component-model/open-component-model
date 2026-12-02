// Package v1alpha1 defines the configuration type odg.client.config.ocm.software/v1alpha1
// of the clients of the Open Delivery Gear service that run in a cluster.
//
// It says where the service is and under which name the cluster is known to it, and
// holds one section per client. The first client is the controller that mirrors
// ScanPolicy objects into the service; it runs in the manager exactly when the startup
// configuration of the manager has an entry of this type.
//
// The client itself is built by
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient.
package v1alpha1
