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

// scanTasks serves scantasks: the scan queue of the service, as far as the identity of
// this server sees it.
type scanTasks struct {
	upstream
}

var _ Adapter = (*scanTasks)(nil)

func (a *scanTasks) New() runtime.Object     { return &scanv1alpha1.ScanTask{} }
func (a *scanTasks) NewList() runtime.Object { return &scanv1alpha1.ScanTaskList{} }
func (a *scanTasks) NamespaceScoped() bool   { return false }
func (a *scanTasks) SingularName() string    { return "scantask" }

// Get returns the task whose id the name is.
func (a *scanTasks) Get(ctx context.Context, _, name string) (runtime.Object, error) {
	id, ok := itemID(name)
	if !ok {
		return nil, apierrors.NewNotFound(scanv1alpha1.Resource(scanv1alpha1.ScanTasks), name)
	}
	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.GetScanTaskWithResponse(bounded, id)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.ScanTasks), name)
	}
	return convertScanTask(&response.JSON200.Task), nil
}

// List returns one page of the queue, ordered by id.
func (a *scanTasks) List(ctx context.Context, req ListRequest) (runtime.Object, error) {
	list := &scanv1alpha1.ScanTaskList{Items: []scanv1alpha1.ScanTask{}}

	if name, exact := req.Fields.RequiresExactMatch(fieldName); exact {
		task, err := a.Get(ctx, "", name)
		switch {
		case apierrors.IsNotFound(err):
			return list, nil
		case err != nil:
			return nil, err
		}
		if found, ok := task.(*scanv1alpha1.ScanTask); ok {
			list.Items = append(list.Items, *found)
		}
		return list, nil
	}

	params := &odgv2.ListScanTasksParams{PageSize: &req.Limit}
	if req.Continue != "" {
		params.PageToken = &req.Continue
	}
	// A value the service does not know selects nothing, and would be refused as a
	// filter: such a list is empty without asking.
	if kinds, selects := selected(req.Labels, scanv1alpha1.LabelKind); selects {
		kinds = valid[odgv2.TaskKind](kinds)
		switch len(kinds) {
		case 0:
			return list, nil
		case 1:
			kind := odgv2.TaskKind(kinds[0])
			params.Kind = &kind
		default:
			// The service filters by one kind; the storage selects among all.
		}
	}
	if states, selects := selected(req.Labels, scanv1alpha1.LabelState); selects {
		states = valid[odgv2.TaskState](states)
		if len(states) == 0 {
			return list, nil
		}
		wanted := make([]odgv2.TaskState, len(states))
		for i, state := range states {
			wanted[i] = odgv2.TaskState(state)
		}
		params.State = &wanted
	}
	// The empty scanner is that of the tasks that resolve a digest, which the filter
	// of the service cannot name.
	if scanners, selects := selected(req.Labels, scanv1alpha1.LabelScanner); selects && len(scanners) == 1 && scanners[0] != "" {
		params.Scanner = &scanners[0]
	}

	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.ListScanTasksWithResponse(bounded, params)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.ScanTasks), "")
	}
	for i := range response.JSON200.Tasks {
		list.Items = append(list.Items, *convertScanTask(&response.JSON200.Tasks[i]))
	}
	list.Continue = response.JSON200.NextPageToken
	return list, nil
}

// enum is a value of an enumeration of the contract.
type enum interface {
	~string
	Valid() bool
}

// valid returns the values that are values of the enumeration E.
func valid[E enum](values []string) []string {
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if E(value).Valid() {
			kept = append(kept, value)
		}
	}
	return kept
}

func convertScanTask(task *odgv2.ScanTask) *scanv1alpha1.ScanTask {
	name := strconv.FormatInt(task.ID, 10)
	converted := &scanv1alpha1.ScanTask{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			UID:  objectUID(scanv1alpha1.ScanTasks, "", name),
			Labels: map[string]string{
				scanv1alpha1.LabelKind:    string(task.Kind),
				scanv1alpha1.LabelScanner: task.Scanner,
				scanv1alpha1.LabelState:   string(task.State),
			},
		},
		Status: scanv1alpha1.ScanTaskStatus{
			Kind:           string(task.Kind),
			Scanner:        task.Scanner,
			Digest:         task.Digest,
			Mode:           string(task.Mode),
			Priority:       string(task.Priority),
			State:          string(task.State),
			Cause:          string(task.Cause),
			Attempts:       int64(task.Attempts),
			Rerun:          task.Rerun,
			EnqueuedAt:     timeOf(task.EnqueuedAt),
			NotBefore:      timeOf(task.NotBefore),
			LeaseOwner:     task.LeaseOwner,
			LeaseExpiresAt: optionalTime(task.LeaseExpiresAt),
			LastError:      task.LastError,
		},
	}
	if enqueued := timeOf(task.EnqueuedAt); enqueued != nil {
		converted.CreationTimestamp = *enqueued
	}
	if usage := task.Resource; usage != nil {
		converted.Status.Resource = &scanv1alpha1.TaskResource{
			Tenant:           usage.Tenant,
			Component:        usage.ComponentName,
			ComponentVersion: usage.ComponentVersion,
			Kind:             string(usage.Kind),
			Name:             usage.Name,
			Version:          usage.Version,
			Type:             usage.Type,
			ExtraIdentity:    usage.ExtraIdentity,
		}
		if task.ResourceID != nil {
			converted.Status.Resource.ID = *task.ResourceID
		}
	}
	return converted
}

func (a *scanTasks) Columns() []metav1.TableColumnDefinition {
	return []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name", Description: "The id of the task"},
		{Name: "Kind", Type: "string", Description: "resolve, content or match"},
		{Name: "Scanner", Type: "string", Description: "The scanner the task is for"},
		{Name: "State", Type: "string", Description: "pending, running, waiting or failed"},
		{Name: "Priority", Type: "string", Description: "low, medium, high or critical"},
		{Name: "Attempts", Type: "integer", Description: "How often the work was started and counted"},
		{Name: "Age", Type: "string", Description: "Since when the task has been asked for"},
		{Name: "Digest", Type: "string", Priority: 1, Description: "The digest of the artifact"},
		{Name: "Lease Owner", Type: "string", Priority: 1, Description: "The worker that holds the task"},
		{Name: "Error", Type: "string", Priority: 1, Description: "The error of the last attempt"},
	}
}

func (a *scanTasks) Cells(obj runtime.Object) []any {
	task, ok := obj.(*scanv1alpha1.ScanTask)
	if !ok {
		return nil
	}
	status := &task.Status
	return []any{
		task.Name, status.Kind, status.Scanner, status.State, status.Priority, status.Attempts, age(status.EnqueuedAt),
		status.Digest, status.LeaseOwner, status.LastError,
	}
}
