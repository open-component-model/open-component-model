package legacy

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// In odg-core an extension is a service of its own with a backlog of custom resources.
// Here the extensions are the configured scanners, and the backlog of one is its lane of
// the scan queue: the routes below are adapters over the scanner and scan services.

// The phases of a backlog item (k8s/backlog.py, BacklogItemPhase).
const (
	phasePending    = "Pending"
	phaseProcessing = "Processing"
	phaseFailed     = "Failed"
)

// priorityNone is the backlog priority of odg-core the queue has no counterpart for.
const priorityNone = "NONE"

// serviceExtensions serves GET /service-extensions (service_extensions.py, class
// ServiceExtensions): the names of the extensions, which are the scanners.
func (a *API) serviceExtensions(r *http.Request, in *request) (answer, error) {
	scanners, err := a.services.Scanners.List(r.Context(), in.principal)
	if err != nil {
		return answer{}, err
	}
	names := make([]string, 0, len(scanners))
	for _, scanner := range scanners {
		names = append(names, scanner.Name)
	}
	return jsonAnswer(http.StatusOK, names)
}

// containerState is the state of a container as far as a scanner has one: it runs, or
// it waits for a reason.
type containerState struct {
	Running *struct{}         `json:"running,omitzero"`
	Waiting *containerWaiting `json:"waiting,omitzero"`
}

type containerWaiting struct {
	Reason string `json:"reason"`
}

type containerStatus struct {
	Name  string         `json:"name"`
	Ready bool           `json:"ready"`
	State containerState `json:"state"`
}

// containerStatuses serves GET /service-extensions/container-statuses
// (service_extensions.py, class ContainerStatuses): one status per scanner named by
// service, or per scanner when none is named. A scanner that answers is a running
// container that is ready; one that does not waits, for the reason of its last error.
func (a *API) containerStatuses(r *http.Request, in *request) (answer, error) {
	scanners, err := a.services.Scanners.List(r.Context(), in.principal)
	if err != nil {
		return answer{}, err
	}
	wanted := in.query["service"]
	statuses := []containerStatus{}
	for _, scanner := range scanners {
		if len(wanted) > 0 && !slices.Contains(wanted, scanner.Name) {
			continue
		}
		status := containerStatus{Name: scanner.Name, Ready: scanner.Status.Healthy}
		if scanner.Status.Healthy {
			status.State.Running = &struct{}{}
		} else {
			status.State.Waiting = &containerWaiting{Reason: scanner.Status.LastError}
		}
		statuses = append(statuses, status)
	}
	return jsonAnswer(http.StatusOK, statuses)
}

// backlogItem is a task of the scan queue as a backlog item of odg-core
// (service_extensions.py, iter_backlog_items; k8s/backlog.py, BacklogItem), with the
// tenant of the usage its artefact is: null when the item shows no artefact.
type backlogItem struct {
	Metadata backlogMetadata `json:"metadata"`
	Spec     backlogSpec     `json:"spec"`
	Status   backlogStatus   `json:"status"`
	Tenant   *string         `json:"tenant"`
}

type backlogMetadata struct {
	UID  string `json:"uid"`
	Name string `json:"name"`
}

type backlogSpec struct {
	// Priority is the number odg-core writes: 1, 2, 4 or 8.
	Priority  int                              `json:"priority"`
	Timestamp *string                          `json:"timestamp"`
	Artefact  *legacymodel.ComponentArtefactID `json:"artefact"`
}

type backlogStatus struct {
	Phase string `json:"phase"`
	// ClaimedAt is always null: the queue records until when a task is leased, not
	// since when.
	ClaimedAt *string       `json:"claimed_at"`
	ClaimedBy *string       `json:"claimed_by"`
	Error     *backlogError `json:"error"`
}

type backlogError struct {
	Message string `json:"message"`
}

// backlogName is the name of the backlog item a task is.
func backlogName(task *store.Task) string {
	return task.Scanner + "-" + strconv.FormatInt(task.ID, 10)
}

// taskOf returns the id of the task a backlog item name stands for.
func taskOf(name string) (int64, bool) {
	id, err := strconv.ParseInt(name[strings.LastIndex(name, "-")+1:], 10, 64)
	return id, err == nil && id > 0
}

// backlogged reports whether a task of the queue is an item of the backlog of its
// scanner: a task that has the scanner scan. A task of the write-back lane is none: it
// writes triage decisions to the source of the scanner, and a client of these routes,
// which asks for scans and watches them, knows nothing to do with it.
func backlogged(task *store.Task) bool {
	return task.Kind != store.TaskWriteback
}

// listBacklogItems serves GET /service-extensions/backlog-items (service_extensions.py,
// BacklogItems.get): the tasks of the queue for one scanner that have it scan
// (backlogged). The artefact of an item is a usage of the artifact of the task.
//
// A task belongs to an artifact, whoever uses it: it is listed once. Without the
// parameter tenant the tasks are those of every artifact a tenant of the principal
// uses, each shown with one of these usages; with it those of the artifacts that
// tenant uses, shown with its usage.
func (a *API) listBacklogItems(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	scanner, err := in.param("service")
	if err != nil {
		return answer{}, err
	}
	items := []backlogItem{}
	usages := map[string]*store.Resource{}
	page := store.Page{Size: store.MaxPageSize}
	for {
		tasks, next, err := a.services.Scans.ListTasks(ctx, in.principal, service.TaskFilter{Scanner: scanner}, page)
		if err != nil {
			return answer{}, err
		}
		for i := range tasks {
			task := &tasks[i]
			if !backlogged(&task.Task) {
				continue
			}
			item := backlogItem{
				Metadata: backlogMetadata{UID: strconv.FormatInt(task.ID, 10), Name: backlogName(&task.Task)},
				Spec:     backlogSpec{Priority: int(task.Priority), Timestamp: formatTime(task.EnqueuedAt)},
				Status:   backlogStatus{Phase: phasePending, ClaimedBy: orNull(task.LeaseOwner)},
			}
			switch task.State {
			case store.TaskRunning, store.TaskWaiting:
				item.Status.Phase = phaseProcessing
			case store.TaskFailed:
				item.Status.Phase = phaseFailed
			case store.TaskPending:
			}
			if task.LastError != "" {
				item.Status.Error = &backlogError{Message: task.LastError}
			}
			var shown *store.Resource
			switch {
			case task.Resource != nil:
				shown = task.Resource
			case task.Digest != "":
				usage, read := usages[task.Digest]
				if !read {
					resources, _, err := a.services.Inventory.List(ctx, in.principal, service.ResourceFilter{Digest: task.Digest}, store.Page{Size: 1})
					if err != nil {
						return answer{}, err
					}
					if len(resources) > 0 {
						usage = &resources[0].Resource
					}
					usages[task.Digest] = usage
				}
				shown = usage
			}
			if shown != nil {
				item.Spec.Artefact, item.Tenant = new(legacymodel.ArtefactOf(&shown.Resource)), &shown.Tenant
			}
			items = append(items, item)
		}
		if next == "" {
			return jsonAnswer(http.StatusOK, items)
		}
		page.Token = next
	}
}

// backlogPriority reads a priority in the names of odg-core (k8s/backlog.py,
// BacklogPriorities), whatever their case.
func backlogPriority(name string) (store.Priority, error) {
	if strings.EqualFold(name, priorityNone) {
		return 0, badRequestf("priority %s asks for no scan", priorityNone)
	}
	priority, err := store.ParsePriority(strings.ToLower(name))
	if err != nil {
		return 0, badRequestf("priority %q is not one of LOW, MEDIUM, HIGH and CRITICAL", name)
	}
	return priority, nil
}

// createBacklogItems serves POST /service-extensions/backlog-items
// (service_extensions.py, BacklogItems.post): scans of the artefacts by one scanner are
// asked for, with priority CRITICAL unless another is named. The answer is 201; an
// artefact no scan policy covers is a conflict (409).
//
// The parameter tenant names whose usage of an artefact is meant. Without it an
// artefact stands for the usage of every tenant the caller may ask scans for; the
// content they share is scanned once.
func (a *API) createBacklogItems(r *http.Request, in *request) (answer, error) {
	scanner, err := in.param("service")
	if err != nil {
		return answer{}, err
	}
	priority := store.PriorityCritical
	if in.query.Has("priority") {
		if priority, err = backlogPriority(in.query.Get("priority")); err != nil {
			return answer{}, err
		}
	}
	var body struct {
		Artefacts []legacymodel.ComponentArtefactID `json:"artefacts"`
	}
	if err := in.decode(&body); err != nil {
		return answer{}, err
	}
	selectors := make([]scan.Resource, 0, len(body.Artefacts))
	for i := range body.Artefacts {
		selector, err := selectorOf(&body.Artefacts[i])
		if err != nil {
			return answer{}, badRequestf("artefacts[%d]: %v", i, err)
		}
		selectors = append(selectors, selector)
	}
	if len(selectors) == 0 {
		return emptyAnswer(http.StatusCreated), nil
	}
	ctx := r.Context()
	trigger := func(p auth.Principal, selectors []scan.Resource) error {
		_, err := a.services.Scans.Trigger(ctx, p, service.TriggerInput{Resources: selectors, Scanners: []string{scanner}, Priority: priority})
		return err
	}
	// The scan service asks for one usage per artefact. An artefact several tenants of
	// the caller use is asked for once per tenant, as that tenant alone.
	writer := writing(in.principal)
	byTenant := map[string][]scan.Resource{}
	// unmatched are the artefacts the caller may ask no scan for: the scan service says
	// why (403 or 409).
	var unmatched []scan.Resource
	several := false
	for _, selector := range selectors {
		var tenants []string
		if len(writer.Bindings) > 0 {
			matched, err := a.services.Inventory.Select(ctx, writer, selector)
			if err != nil {
				return answer{}, err
			}
			tenants = tenantsOf(matched)
		}
		several = several || len(tenants) > 1
		if len(tenants) == 0 {
			unmatched = append(unmatched, selector)
		}
		for _, tenant := range tenants {
			byTenant[tenant] = append(byTenant[tenant], selector)
		}
	}
	if !several {
		if err := trigger(in.principal, selectors); err != nil {
			return answer{}, err
		}
		return emptyAnswer(http.StatusCreated), nil
	}
	if len(unmatched) > 0 {
		if err := trigger(in.principal, unmatched); err != nil {
			return answer{}, err
		}
	}
	for _, tenant := range slices.Sorted(maps.Keys(byTenant)) {
		only, err := restricted(in.principal, tenant)
		if err != nil {
			return answer{}, err
		}
		if err := trigger(only, byTenant[tenant]); err != nil {
			return answer{}, err
		}
	}
	return emptyAnswer(http.StatusCreated), nil
}

// updateBacklogItem serves PUT /service-extensions/backlog-items (service_extensions.py,
// BacklogItems.put): the priority of the task behind a backlog item is changed. An item
// that does not exist (anymore) is ignored, as in odg-core. The answer is 204.
//
// A task is named by its item and belongs to an artifact, not to a tenant: the
// parameter tenant selects nothing here, and what the caller may change is decided by
// the scan service with every role the caller holds.
func (a *API) updateBacklogItem(r *http.Request, in *request) (answer, error) {
	name, err := in.param("name")
	if err != nil {
		return answer{}, err
	}
	var body struct {
		Spec struct {
			Priority jsontext.Value `json:"priority"`
		} `json:"spec"`
	}
	if err := in.decode(&body); err != nil {
		return answer{}, err
	}
	var priority store.Priority
	switch body.Spec.Priority.Kind() {
	case '0':
		var number int16
		if err := json.Unmarshal(body.Spec.Priority, &number); err != nil || !store.Priority(number).Valid() {
			return answer{}, badRequestf("spec.priority %s is not one of 1, 2, 4 and 8", body.Spec.Priority)
		}
		priority = store.Priority(number)
	case '"':
		var written string
		if err := json.Unmarshal(body.Spec.Priority, &written); err != nil {
			return answer{}, badRequestf("spec.priority cannot be read")
		}
		if priority, err = backlogPriority(written); err != nil {
			return answer{}, err
		}
	default:
		return answer{}, badRequestf("spec.priority is required")
	}
	id, ok := taskOf(name)
	if !ok {
		return emptyAnswer(http.StatusNoContent), nil
	}
	if _, err := a.services.Scans.UpdatePriority(r.Context(), in.caller, id, priority); err != nil && !errors.Is(err, service.ErrNotFound) {
		return answer{}, err
	}
	return emptyAnswer(http.StatusNoContent), nil
}

// deleteBacklogItems serves DELETE /service-extensions/backlog-items
// (service_extensions.py, BacklogItems.delete): the tasks behind the named backlog
// items are removed from the queue. The answer is 204. As for a change of priority, the
// parameter tenant selects nothing.
func (a *API) deleteBacklogItems(r *http.Request, in *request) (answer, error) {
	if _, err := in.param("name"); err != nil {
		return answer{}, err
	}
	for _, name := range in.query["name"] {
		id, ok := taskOf(name)
		if !ok {
			continue
		}
		if err := a.services.Scans.DeleteTask(r.Context(), in.caller, id); err != nil && !errors.Is(err, service.ErrNotFound) {
			return answer{}, err
		}
	}
	return emptyAnswer(http.StatusNoContent), nil
}
