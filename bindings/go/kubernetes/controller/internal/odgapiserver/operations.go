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

// operations serves operations: the long-running work of the service, newest first.
//
// The service shows operations to an identity with a reading role for the empty tenant
// only; to any other the list is empty and every get answers NotFound.
type operations struct {
	upstream
}

var _ Adapter = (*operations)(nil)

func (a *operations) New() runtime.Object     { return &scanv1alpha1.Operation{} }
func (a *operations) NewList() runtime.Object { return &scanv1alpha1.OperationList{} }
func (a *operations) NamespaceScoped() bool   { return false }
func (a *operations) SingularName() string    { return "operation" }

// Get returns the operation whose id the name is.
func (a *operations) Get(ctx context.Context, _, name string) (runtime.Object, error) {
	id, ok := itemID(name)
	if !ok {
		return nil, apierrors.NewNotFound(scanv1alpha1.Resource(scanv1alpha1.Operations), name)
	}
	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.GetOperationWithResponse(bounded, id)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.Operations), name)
	}
	return convertOperation(&response.JSON200.Operation), nil
}

// List returns one page of the operations, newest first.
func (a *operations) List(ctx context.Context, req ListRequest) (runtime.Object, error) {
	list := &scanv1alpha1.OperationList{Items: []scanv1alpha1.Operation{}}

	if name, exact := req.Fields.RequiresExactMatch(fieldName); exact {
		operation, err := a.Get(ctx, "", name)
		switch {
		case apierrors.IsNotFound(err):
			return list, nil
		case err != nil:
			return nil, err
		}
		if found, ok := operation.(*scanv1alpha1.Operation); ok {
			list.Items = append(list.Items, *found)
		}
		return list, nil
	}

	params := &odgv2.ListOperationsParams{PageSize: &req.Limit}
	if req.Continue != "" {
		params.PageToken = &req.Continue
	}
	// A value the service does not know selects nothing, and would be refused as a
	// filter: such a list is empty without asking.
	if kinds, selects := selected(req.Labels, scanv1alpha1.LabelKind); selects {
		kinds = valid[odgv2.OperationKind](kinds)
		if len(kinds) == 0 {
			return list, nil
		}
		wanted := make([]odgv2.OperationKind, len(kinds))
		for i, kind := range kinds {
			wanted[i] = odgv2.OperationKind(kind)
		}
		params.Kind = &wanted
	}
	if states, selects := selected(req.Labels, scanv1alpha1.LabelState); selects {
		states = valid[odgv2.OperationState](states)
		if len(states) == 0 {
			return list, nil
		}
		wanted := make([]odgv2.OperationState, len(states))
		for i, state := range states {
			wanted[i] = odgv2.OperationState(state)
		}
		params.State = &wanted
	}

	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.ListOperationsWithResponse(bounded, params)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.Operations), "")
	}
	for i := range response.JSON200.Operations {
		list.Items = append(list.Items, *convertOperation(&response.JSON200.Operations[i]))
	}
	list.Continue = response.JSON200.NextPageToken
	return list, nil
}

func convertOperation(operation *odgv2.Operation) *scanv1alpha1.Operation {
	name := strconv.FormatInt(operation.ID, 10)
	converted := &scanv1alpha1.Operation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			UID:  objectUID(scanv1alpha1.Operations, "", name),
			Labels: map[string]string{
				scanv1alpha1.LabelKind:  string(operation.Kind),
				scanv1alpha1.LabelState: string(operation.State),
			},
		},
		Status: scanv1alpha1.OperationStatus{
			Kind:       string(operation.Kind),
			Subject:    operation.Subject,
			State:      string(operation.State),
			Processed:  operation.Processed,
			Total:      operation.Total,
			Actor:      operation.Actor,
			StartedAt:  optionalTime(operation.StartedAt),
			FinishedAt: optionalTime(operation.FinishedAt),
			Error:      operation.Error,
		},
	}
	if created := timeOf(operation.CreatedAt); created != nil {
		converted.CreationTimestamp = *created
	}
	return converted
}

func (a *operations) Columns() []metav1.TableColumnDefinition {
	return []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name", Description: "The id of the operation"},
		{Name: "Kind", Type: "string", Description: "triage_policy_activation, legacy_import or rematch_wave"},
		{Name: "Subject", Type: "string", Description: "What the operation works on"},
		{Name: "State", Type: "string", Description: "pending, running, succeeded, failed or superseded"},
		{Name: "Progress", Type: "string", Description: "How much is done of how much there is to do"},
		{Name: "Started", Type: "string", Description: "How long ago the work began"},
		{Name: "Finished", Type: "string", Description: "How long ago it ended"},
	}
}

func (a *operations) Cells(obj runtime.Object) []any {
	operation, ok := obj.(*scanv1alpha1.Operation)
	if !ok {
		return nil
	}
	status := &operation.Status
	progress := strconv.FormatInt(status.Processed, 10)
	if status.Total != nil {
		progress += "/" + strconv.FormatInt(*status.Total, 10)
	}
	return []any{
		operation.Name, status.Kind, status.Subject, status.State, progress, age(status.StartedAt), age(status.FinishedAt),
	}
}
