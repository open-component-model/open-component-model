package odgapiserver

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
)

var (
	// Scheme knows the types of the group scan.delivery.ocm.software, under their
	// version and under the internal version the generic API server works with.
	Scheme = runtime.NewScheme()
	// Codecs are the serializers of Scheme.
	Codecs = serializer.NewCodecFactory(Scheme)

	// openAPIScheme knows the types under their version only. The names of the OpenAPI
	// definitions are taken from it: taken from Scheme, the published documents would
	// list every kind a second time with the version "__internal".
	openAPIScheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(scanv1alpha1.AddToScheme(Scheme))
	utilruntime.Must(scanv1alpha1.AddToScheme(openAPIScheme))
	// The group has one version, so the same Go types serve as the internal ones and
	// there is nothing to convert.
	Scheme.AddKnownTypes(
		schema.GroupVersion{Group: scanv1alpha1.GroupName, Version: runtime.APIVersionInternal},
		scanv1alpha1.KnownTypes()...,
	)
	utilruntime.Must(Scheme.SetVersionPriority(scanv1alpha1.SchemeGroupVersion))

	// What the generic API server answers with itself: list and get options, Status,
	// and the discovery documents.
	metav1.AddToGroupVersion(Scheme, schema.GroupVersion{Version: "v1"})
	Scheme.AddUnversionedTypes(schema.GroupVersion{Version: "v1"},
		&metav1.Status{}, &metav1.APIVersions{}, &metav1.APIGroupList{}, &metav1.APIGroup{}, &metav1.APIResourceList{})
}
