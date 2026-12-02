package odgapiserver

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
)

// MaxPageSize is the largest page a list asks the service for, which is the largest the
// service returns. A list without limit, or with a larger one, is answered in pages of
// this size.
const MaxPageSize = 500

// The fields a field selector can name.
const (
	fieldName      = "metadata.name"
	fieldNamespace = "metadata.namespace"
)

// ListRequest is what a list hands to an [Adapter].
type ListRequest struct {
	// Namespace is the namespace asked for. Empty for a cluster-scoped resource and for
	// a list across all namespaces.
	Namespace string
	// Limit is the page size, 1 to [MaxPageSize].
	Limit int
	// Continue is the page token of the service; empty for the first page.
	Continue string
	// Labels is never nil. The adapter turns what it can of it into filters of its
	// request; the storage applies the whole selector to what the adapter returns.
	Labels labels.Selector
	// Fields is never nil and names only metadata.name and metadata.namespace. The
	// storage applies it to what the adapter returns, as it does with Labels.
	Fields fields.Selector
}

// Adapter is the part of the read-only storage that knows one resource: how its objects
// are read from the service, and how they are shown in a table.
type Adapter interface {
	// New returns an empty object of the kind.
	New() runtime.Object
	// NewList returns an empty list of the kind.
	NewList() runtime.Object
	// NamespaceScoped reports whether the resource is namespaced.
	NamespaceScoped() bool
	// SingularName is the singular of the resource name.
	SingularName() string
	// Get returns one object. An object that does not exist is an error for which
	// apierrors.IsNotFound holds.
	Get(ctx context.Context, namespace, name string) (runtime.Object, error)
	// List returns one page. metadata.continue of the list is the token of the next
	// page, empty on the last one. The page can hold objects the selectors of the
	// request do not match.
	List(ctx context.Context, req ListRequest) (runtime.Object, error)
	// Columns are the columns of the table.
	Columns() []metav1.TableColumnDefinition
	// Cells returns the row of an object, one cell per column.
	Cells(obj runtime.Object) []any
}

// Storage is the read-only REST storage of one resource. It implements get and list,
// and nothing else: without the interfaces for watching, creating, updating and
// deleting, discovery advertises exactly the verbs get and list, and the generic server
// answers everything else with 405.
type Storage struct {
	adapter Adapter
}

var (
	_ rest.Storage              = (*Storage)(nil)
	_ rest.Scoper               = (*Storage)(nil)
	_ rest.SingularNameProvider = (*Storage)(nil)
	_ rest.Getter               = (*Storage)(nil)
	_ rest.Lister               = (*Storage)(nil) // includes rest.TableConvertor
)

// NewStorage returns the read-only storage of the resource of an adapter.
func NewStorage(a Adapter) *Storage {
	return &Storage{adapter: a}
}

// New implements rest.Storage.
func (s *Storage) New() runtime.Object {
	return s.adapter.New()
}

// Destroy implements rest.Storage. There is nothing to release.
func (s *Storage) Destroy() {}

// NewList implements rest.Lister.
func (s *Storage) NewList() runtime.Object {
	return s.adapter.NewList()
}

// NamespaceScoped implements rest.Scoper.
func (s *Storage) NamespaceScoped() bool {
	return s.adapter.NamespaceScoped()
}

// GetSingularName implements rest.SingularNameProvider.
func (s *Storage) GetSingularName() string {
	return s.adapter.SingularName()
}

// Get implements rest.Getter.
func (s *Storage) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	return s.adapter.Get(ctx, genericapirequest.NamespaceValue(ctx), name)
}

// List implements rest.Lister. The resource version options of the request mean nothing
// here (nothing has a resource version) and are ignored.
func (s *Storage) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	req := ListRequest{
		Namespace: genericapirequest.NamespaceValue(ctx),
		Limit:     MaxPageSize,
		Labels:    labels.Everything(),
		Fields:    fields.Everything(),
	}
	// The generic server always passes options; the interface allows none.
	if options != nil {
		if options.Limit > 0 && options.Limit < MaxPageSize {
			req.Limit = int(options.Limit)
		}
		req.Continue = options.Continue
		if options.LabelSelector != nil {
			req.Labels = options.LabelSelector
		}
		if options.FieldSelector != nil {
			req.Fields = options.FieldSelector
		}
	}
	for _, requirement := range req.Fields.Requirements() {
		if requirement.Field != fieldName && requirement.Field != fieldNamespace {
			return nil, apierrors.NewBadRequest(
				"field selector on " + requirement.Field + " is not supported: only " + fieldName + " and " + fieldNamespace + " are")
		}
	}
	// A namespaced resource listed across all namespaces with a selector that asks
	// for one namespace is the list of that namespace.
	if namespace, exact := req.Fields.RequiresExactMatch(fieldNamespace); exact && req.Namespace == "" && s.adapter.NamespaceScoped() {
		req.Namespace = namespace
	}

	list, err := s.adapter.List(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.Labels.Empty() && req.Fields.Empty() {
		return list, nil
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return nil, err
	}
	kept := make([]runtime.Object, 0, len(items))
	for _, item := range items {
		object, err := meta.Accessor(item)
		if err != nil {
			return nil, err
		}
		if req.Labels.Matches(labels.Set(object.GetLabels())) &&
			req.Fields.Matches(fields.Set{fieldName: object.GetName(), fieldNamespace: object.GetNamespace()}) {
			kept = append(kept, item)
		}
	}
	if err := meta.SetList(list, kept); err != nil {
		return nil, err
	}
	return list, nil
}

// ConvertToTable implements rest.TableConvertor for an object and for a list.
func (s *Storage) ConvertToTable(_ context.Context, object runtime.Object, tableOptions runtime.Object) (*metav1.Table, error) {
	var table metav1.Table
	row := func(obj runtime.Object) error {
		table.Rows = append(table.Rows, metav1.TableRow{
			Cells:  s.adapter.Cells(obj),
			Object: runtime.RawExtension{Object: obj},
		})
		return nil
	}
	if meta.IsListType(object) {
		if err := meta.EachListItem(object, row); err != nil {
			return nil, err
		}
	} else if err := row(object); err != nil {
		return nil, err
	}
	if list, err := meta.ListAccessor(object); err == nil {
		table.ResourceVersion = list.GetResourceVersion()
		table.Continue = list.GetContinue()
		table.RemainingItemCount = list.GetRemainingItemCount()
	} else if single, err := meta.CommonAccessor(object); err == nil {
		table.ResourceVersion = single.GetResourceVersion()
	}
	if options, ok := tableOptions.(*metav1.TableOptions); !ok || !options.NoHeaders {
		table.ColumnDefinitions = s.adapter.Columns()
	}
	return &table, nil
}

// selected returns the values a label selector admits for a label: those of its first
// requirement on the label that is an equality or a set membership. Such a requirement
// can be turned into a filter of a request to the service. found is false when the
// selector has none for the label.
func selected(selector labels.Selector, label string) (values []string, found bool) {
	requirements, _ := selector.Requirements()
	for _, requirement := range requirements {
		if requirement.Key() != label {
			continue
		}
		switch requirement.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In:
			return requirement.Values().List(), true
		default:
			// Negations and existence checks are left to the storage, which applies
			// the whole selector to every page.
		}
	}
	return nil, false
}
