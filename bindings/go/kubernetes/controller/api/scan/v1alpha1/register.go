package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// GroupName is the API group the aggregated API server serves.
	GroupName = "scan.delivery.ocm.software"
	// Version is the version of the types of this package.
	Version = "v1alpha1"
)

// The resources of the group, as they are spelled in a request path.
const (
	// ResourceReports is the resource of the kind ResourceReport.
	ResourceReports = "resourcereports"
	// ScanTasks is the resource of the kind ScanTask.
	ScanTasks = "scantasks"
	// Scanners is the resource of the kind Scanner.
	Scanners = "scanners"
	// Operations is the resource of the kind Operation.
	Operations = "operations"
)

// The labels the objects of the group carry. A selector on one of them with an exact
// value is turned into a filter of the request to the service.
const (
	// LabelPolicy is the label of a ResourceReport that holds the name of its
	// ScanPolicy.
	LabelPolicy = GroupName + "/policy"
	// LabelKind is the label of a ScanTask and of an Operation that holds its kind.
	LabelKind = GroupName + "/kind"
	// LabelScanner is the label of a ScanTask that holds the scanner it is for; the
	// value is empty for a task that resolves a digest.
	LabelScanner = GroupName + "/scanner"
	// LabelState is the label of a ScanTask and of an Operation that holds its state.
	LabelState = GroupName + "/state"
)

// SchemeGroupVersion is the group version of the types of this package.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

var (
	// SchemeBuilder collects the functions that register the types of this package.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme registers the types of this package with a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// Resource returns the group resource of a resource name of this group.
func Resource(resource string) schema.GroupResource {
	return SchemeGroupVersion.WithResource(resource).GroupResource()
}

// KnownTypes returns a new instance of every kind of this group and of its list. The
// aggregated API server registers them a second time under the internal version.
func KnownTypes() []runtime.Object {
	return []runtime.Object{
		&ResourceReport{}, &ResourceReportList{},
		&ScanTask{}, &ScanTaskList{},
		&Scanner{}, &ScannerList{},
		&Operation{}, &OperationList{},
	}
}

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion, KnownTypes()...)
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
