package odgapiserver

import (
	"context"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
)

// scanners serves scanners: the scanners the service is configured with.
//
// The service lists them all at once, in the order of its configuration. A get reads
// that list, and so does every page of a list here: the token of a page is the number
// of scanners before it.
type scanners struct {
	upstream
}

var _ Adapter = (*scanners)(nil)

func (a *scanners) New() runtime.Object     { return &scanv1alpha1.Scanner{} }
func (a *scanners) NewList() runtime.Object { return &scanv1alpha1.ScannerList{} }
func (a *scanners) NamespaceScoped() bool   { return false }
func (a *scanners) SingularName() string    { return "scanner" }

// Get returns the scanner of that name.
func (a *scanners) Get(ctx context.Context, _, name string) (runtime.Object, error) {
	list, err := a.list(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].Name == name {
			return &list.Items[i], nil
		}
	}
	return nil, apierrors.NewNotFound(scanv1alpha1.Resource(scanv1alpha1.Scanners), name)
}

// List returns one page of the scanners.
func (a *scanners) List(ctx context.Context, req ListRequest) (runtime.Object, error) {
	list, err := a.list(ctx)
	if err != nil {
		return nil, err
	}
	total, from := len(list.Items), 0
	if req.Continue != "" {
		from, err = strconv.Atoi(req.Continue)
		if err != nil || from < 0 || from > total || strconv.Itoa(from) != req.Continue {
			return nil, apierrors.NewBadRequest("invalid continue token")
		}
	}
	to := min(from+req.Limit, total)
	list.Items = list.Items[from:to]
	if to < total {
		list.Continue = strconv.Itoa(to)
	}
	return list, nil
}

func (a *scanners) list(ctx context.Context) (*scanv1alpha1.ScannerList, error) {
	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.ListScannersWithResponse(bounded)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.Scanners), "")
	}
	list := &scanv1alpha1.ScannerList{Items: make([]scanv1alpha1.Scanner, 0, len(response.JSON200.Scanners))}
	for i := range response.JSON200.Scanners {
		list.Items = append(list.Items, convertScanner(&response.JSON200.Scanners[i]))
	}
	return list, nil
}

func convertScanner(scanner *odgv2.Scanner) scanv1alpha1.Scanner {
	return scanv1alpha1.Scanner{
		ObjectMeta: metav1.ObjectMeta{
			Name: scanner.Name,
			UID:  objectUID(scanv1alpha1.Scanners, "", scanner.Name),
		},
		Status: scanv1alpha1.ScannerStatus{
			Endpoint:            scanner.Endpoint,
			Healthy:             scanner.Healthy,
			LastError:           scanner.LastError,
			Version:             scanner.Version,
			CheckedAt:           optionalTime(scanner.CheckedAt),
			SucceededAt:         optionalTime(scanner.SucceededAt),
			DBUpdatedAt:         optionalTime(scanner.DBUpdatedAt),
			FindingTypes:        scanner.FindingTypes,
			ResourceTypes:       scanner.ResourceTypes,
			TargetKinds:         scanner.TargetKinds,
			SBOMFrom:            scanner.SbomFrom,
			ChangeFeed:          scanner.ChangeFeed,
			ChangeFeedCheckedAt: optionalTime(scanner.ChangeFeedCheckedAt),
			Pending:             scanner.Pending,
			Running:             scanner.Running,
			Waiting:             scanner.Waiting,
			Failed:              scanner.Failed,
		},
	}
}

func (a *scanners) Columns() []metav1.TableColumnDefinition {
	return []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name", Description: "The name of the scanner, which is the datasource of its findings"},
		{Name: "Healthy", Type: "boolean", Description: "The scanner answered when it was last asked for its capabilities"},
		{Name: "Version", Type: "string", Description: "The version the scanner declared last"},
		{Name: "DB Updated", Type: "string", Description: "How long ago its vulnerability database was updated"},
		{Name: "Pending", Type: "integer", Description: "Tasks for the scanner that wait for a worker"},
		{Name: "Running", Type: "integer", Description: "Tasks for the scanner a worker holds"},
		{Name: "Waiting", Type: "integer", Description: "Tasks the scanner has accepted and reports on later"},
		{Name: "Failed", Type: "integer", Description: "Tasks for the scanner that failed for good"},
	}
}

func (a *scanners) Cells(obj runtime.Object) []any {
	scanner, ok := obj.(*scanv1alpha1.Scanner)
	if !ok {
		return nil
	}
	status := &scanner.Status
	return []any{
		scanner.Name, status.Healthy, status.Version, age(status.DBUpdatedAt),
		status.Pending, status.Running, status.Waiting, status.Failed,
	}
}
