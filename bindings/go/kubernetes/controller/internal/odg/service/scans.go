package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Scans are the scan queue and the history of executed scans.
type Scans struct{ *core }

// Task is a task of the scan queue.
type Task struct {
	store.Task

	// Resource is the resource a resolve task resolves, nil for other tasks.
	Resource *store.Resource
}

// TaskFilter selects tasks. An empty field does not restrict.
type TaskFilter struct {
	Scanner string
	Kind    store.TaskKind
	States  []store.TaskState
	// Digest selects the tasks of one artifact.
	Digest string
}

// ScanFilter selects executed scans. An empty field does not restrict.
type ScanFilter struct {
	// Digest selects the scans of one artifact.
	Digest  string
	Scanner string
	// From and To bound when the scans finished: From inclusive, To exclusive.
	From time.Time
	To   time.Time
}

// TriggerInput asks for scans of resources.
type TriggerInput struct {
	// Resources are selectors (see Inventory.Select); each must match exactly one
	// resource the principal sees.
	Resources []scan.Resource
	// Scanners are the scanners to scan with; none stands for every scanner that scans
	// the resource (scanners.Registry.Select).
	Scanners []string
	// Priority is the priority of the tasks; zero is store.PriorityCritical.
	Priority store.Priority
	// Mode is what a content scan is given; empty is scan.DefaultMode.
	Mode scan.Mode
}

// ListTasks returns one page of the tasks the principal sees, ordered by id: the tasks
// of visible artifacts and the resolve tasks of visible resources.
func (s Scans) ListTasks(ctx context.Context, p auth.Principal, f TaskFilter, page store.Page) ([]Task, string, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	stored, next, err := s.store.ListTasks(ctx, store.TaskFilter{
		Visible: visible, Scanner: f.Scanner, Kind: f.Kind, States: f.States, Digest: f.Digest,
	}, page)
	if err != nil {
		return nil, "", badToken(err)
	}
	tasks, err := s.tasks(ctx, s.store.Queries, stored)
	return tasks, next, err
}

// tasks adds to resolve tasks the resource they resolve.
func (c *core) tasks(ctx context.Context, q store.Queries, stored []store.Task) ([]Task, error) {
	tasks := make([]Task, len(stored))
	var ids []int64
	for i := range stored {
		tasks[i].Task = stored[i]
		if stored[i].ResourceID != nil {
			ids = append(ids, *stored[i].ResourceID)
		}
	}
	if len(ids) == 0 {
		return tasks, nil
	}
	slices.Sort(ids)
	resources, err := q.GetResources(ctx, slices.Compact(ids))
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].ResourceID == nil {
			continue
		}
		at, found := slices.BinarySearchFunc(resources, *tasks[i].ResourceID, func(r store.Resource, id int64) int { return cmp.Compare(r.ID, id) })
		if found {
			tasks[i].Resource = &resources[at]
		}
	}
	return tasks, nil
}

// task returns a task when it is visible in the scope: the artifact of the task, or the
// resource it resolves, is. It returns nil for a task that does not exist or is not
// visible.
func (c *core) task(ctx context.Context, id int64, scope auth.Scope) (*store.Task, error) {
	task, err := c.store.GetTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var seen bool
	switch {
	case scope.All():
		seen = true
	case task.ResourceID != nil:
		seen, err = c.resourceVisible(ctx, *task.ResourceID, scope)
	case task.Digest != "":
		var visible store.Tenants
		if visible, err = c.visible(ctx, scope); err == nil {
			seen, err = c.artifactVisible(ctx, task.Digest, visible)
		}
	}
	if err != nil || !seen {
		return nil, err
	}
	return task, nil
}

// GetTask returns a task the principal sees.
func (s Scans) GetTask(ctx context.Context, p auth.Principal, id int64) (*Task, error) {
	scope, err := scopeOf(p, readers)
	if err != nil {
		return nil, err
	}
	task, err := s.task(ctx, id, scope)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, notFoundf("task %d does not exist", id)
	}
	return s.one(ctx, s.store.Queries, task)
}

// one returns a single task as the lists return it.
func (c *core) one(ctx context.Context, q store.Queries, task *store.Task) (*Task, error) {
	tasks, err := c.tasks(ctx, q, []store.Task{*task})
	if err != nil {
		return nil, err
	}
	return &tasks[0], nil
}

// writable returns a task the principal may change: one it sees with a role that
// permits changing the queue.
func (c *core) writable(ctx context.Context, p auth.Principal, id int64) (*store.Task, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	task, err := c.task(ctx, id, write)
	if err != nil || task != nil {
		return task, err
	}
	// Seen as a reader only, or not at all?
	if task, err = c.task(ctx, id, p.Scope(readers...)); err != nil {
		return nil, err
	}
	if task == nil {
		return nil, notFoundf("task %d does not exist", id)
	}
	return nil, deniedf("no role of the principal permits changing task %d", id)
}

// taskEvent is the event of a change of a task a client asked for. It names what the
// task is about, which is what makes it visible: its artifact, or the resource it
// resolves.
func taskEvent(kind string, p auth.Principal, task *store.Task, more map[string]any) (store.Event, error) {
	members := map[string]any{"task_id": task.ID, "kind": string(task.Kind), "priority": task.Priority.String()}
	if task.Scanner != "" {
		members["scanner"] = task.Scanner
	}
	for member, value := range more {
		members[member] = value
	}
	data, err := eventData(members)
	if err != nil {
		return store.Event{}, err
	}
	return store.Event{Kind: kind, Actor: p.Actor(), ArtifactID: task.ArtifactID, ResourceID: task.ResourceID, Data: data}, nil
}

// UpdatePriority changes the priority of a task and returns the task.
func (s Scans) UpdatePriority(ctx context.Context, p auth.Principal, id int64, priority store.Priority) (*Task, error) {
	if !priority.Valid() {
		return nil, invalidf("priority must be one of low, medium, high and critical")
	}
	before, err := s.writable(ctx, p, id)
	if err != nil {
		return nil, err
	}
	var updated *Task
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		task, err := tx.UpdatePriority(ctx, id, priority)
		if errors.Is(err, store.ErrNotFound) {
			return notFoundf("task %d does not exist", id)
		}
		if err != nil {
			return err
		}
		if before.Priority != priority {
			event, err := taskEvent(store.EventScanTaskPriorityChanged, p, task, map[string]any{"previous": before.Priority.String()})
			if err != nil {
				return err
			}
			if err := tx.AppendEvent(ctx, event); err != nil {
				return err
			}
		}
		updated, err = s.one(ctx, tx.Queries, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// Retry makes a failed task pending again and returns it. A task in another state is a
// conflict.
func (s Scans) Retry(ctx context.Context, p auth.Principal, id int64) (*Task, error) {
	if _, err := s.writable(ctx, p, id); err != nil {
		return nil, err
	}
	var retried *Task
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		task, err := tx.Retry(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFailed):
			return conflictf("task %d has not failed; only a failed task is retried", id)
		case errors.Is(err, store.ErrNotFound):
			return notFoundf("task %d does not exist", id)
		case err != nil:
			return err
		}
		event, err := taskEvent(store.EventScanTaskRetried, p, task, nil)
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(ctx, event); err != nil {
			return err
		}
		retried, err = s.one(ctx, tx.Queries, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	return retried, nil
}

// DeleteTask removes a task from the queue, whatever its state.
func (s Scans) DeleteTask(ctx context.Context, p auth.Principal, id int64) error {
	task, err := s.writable(ctx, p, id)
	if err != nil {
		return err
	}
	return s.store.InTx(ctx, func(tx *store.Tx) error {
		deleted, err := tx.DeleteTasks(ctx, []int64{id})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return notFoundf("task %d does not exist", id)
		}
		event, err := taskEvent(store.EventScanTaskDeleted, p, task, map[string]any{"state": string(task.State)})
		if err != nil {
			return err
		}
		return tx.AppendEvent(ctx, event)
	})
}

// Trigger enqueues scans of resources with the cause store.CauseTrigger and returns the
// tasks as they are queued, ordered by id; a task several resources share is returned
// once.
//
// Every selector must match exactly one resource the principal may ask scans for. For a
// resource whose artifact is known, one task per scanner is asked for: a content task
// when the scanner never scanned the artifact successfully, a match task otherwise. For
// a resource without digest a resolve task is asked for. A resource that matches nothing
// visible, or whose content cannot be fetched because only uploads or imports use its
// artifact, is a conflict: no scan policy covers it.
func (s Scans) Trigger(ctx context.Context, p auth.Principal, in TriggerInput) ([]Task, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	if len(in.Resources) == 0 {
		return nil, invalidf("resources: at least one resource is required")
	}
	if in.Priority == 0 {
		in.Priority = store.PriorityCritical
	}
	if !in.Priority.Valid() {
		return nil, invalidf("priority must be one of low, medium, high and critical")
	}
	if in.Mode == "" {
		in.Mode = scan.DefaultMode
	}
	if _, err := scan.ParseMode(string(in.Mode)); err != nil {
		return nil, invalidf("mode %q is not one of binary, sbom and sbom_with_binary_fallback", in.Mode)
	}
	for _, name := range in.Scanners {
		if _, ok := s.scanners.Get(name); !ok {
			return nil, invalidf("scanner %q is not configured", name)
		}
	}
	for _, selector := range in.Resources {
		if _, err := selectorFilter(selector); err != nil {
			return nil, err
		}
	}
	writable, err := s.visible(ctx, write)
	if err != nil {
		return nil, err
	}
	readable, err := s.visible(ctx, p.Scope(readers...))
	if err != nil {
		return nil, err
	}
	policy, err := s.policy(ctx)
	if err != nil {
		return nil, err
	}
	traceparent := telemetry.Traceparent(ctx)

	var requests []store.NewTask
	for _, selector := range in.Resources {
		matched, err := s.match(ctx, writable, selector)
		if err != nil {
			return nil, err
		}
		if len(matched) > 1 {
			return nil, invalidf("resource %s matches %d resources; name the component version, the version or the extra identity",
				describe(selector), len(matched))
		}
		if len(matched) == 0 {
			seen, err := s.match(ctx, readable, selector)
			if err != nil {
				return nil, err
			}
			if len(seen) > 0 {
				return nil, deniedf("no role of the principal permits asking for scans of resource %s", describe(selector))
			}
			return nil, conflictf("resource %s is not covered by a scan policy: no tracked resource matches it", describe(selector))
		}
		resource := matched[0]
		task := store.NewTask{Mode: in.Mode, Priority: in.Priority, Cause: store.CauseTrigger, Traceparent: traceparent}
		if resource.ArtifactID == nil {
			if len(resource.Repository) == 0 {
				return nil, conflictf("resource %s is not covered by a scan policy: its content cannot be fetched", describe(selector))
			}
			task.Kind, task.ResourceID = store.TaskResolve, resource.ID
			requests = append(requests, task)
			continue
		}
		if _, err := s.store.UsageFor(ctx, *resource.ArtifactID); errors.Is(err, store.ErrNotFound) {
			return nil, conflictf("resource %s is not covered by a scan policy: only uploads or imports use its artifact", describe(selector))
		} else if err != nil {
			return nil, err
		}
		selected, err := s.scanners.Select(resource.Resource.Resource, policy, in.Scanners)
		if err != nil {
			return nil, invalidf("%v", err)
		}
		for _, scanner := range selected {
			task.Kind, task.Scanner, task.ArtifactID = store.TaskContent, scanner, *resource.ArtifactID
			for i := range resource.LastScans {
				if resource.LastScans[i].Scanner == scanner && resource.LastScans[i].SucceededAt != nil {
					task.Kind = store.TaskMatch
				}
			}
			requests = append(requests, task)
		}
	}

	// Tasks are enqueued in a stable order: resolve tasks by resource, the others by
	// scanner and artifact.
	slices.SortFunc(requests, func(a, b store.NewTask) int {
		return cmp.Or(cmp.Compare(a.Scanner, b.Scanner), cmp.Compare(a.ArtifactID, b.ArtifactID), cmp.Compare(a.ResourceID, b.ResourceID))
	})
	requests = slices.CompactFunc(requests, func(a, b store.NewTask) bool {
		return a.Scanner == b.Scanner && a.ArtifactID == b.ArtifactID && a.ResourceID == b.ResourceID
	})

	var tasks []Task
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		queued := make([]store.Task, 0, len(requests))
		events := make([]store.Event, 0, len(requests))
		for _, request := range requests {
			task, err := tx.Enqueue(ctx, request)
			if err != nil {
				return fmt.Errorf("enqueueing a %s task: %w", request.Kind, err)
			}
			event, err := taskEvent(store.EventScanTaskTriggered, p, task, map[string]any{"state": string(task.State)})
			if err != nil {
				return err
			}
			queued, events = append(queued, *task), append(events, event)
		}
		if err := tx.AppendEvents(ctx, events); err != nil {
			return err
		}
		slices.SortFunc(queued, func(a, b store.Task) int { return cmp.Compare(a.ID, b.ID) })
		var err error
		tasks, err = s.tasks(ctx, tx.Queries, queued)
		return err
	})
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// List returns one page of the executed scans of artifacts the principal sees, newest
// first.
func (s Scans) List(ctx context.Context, p auth.Principal, f ScanFilter, page store.Page) ([]store.Scan, string, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return nil, "", invalidf("from must be before to")
	}
	scans, next, err := s.store.ListScans(ctx, store.ScanFilter{
		Visible: visible, Digest: f.Digest, Scanner: f.Scanner, From: f.From, To: f.To,
	}, page)
	return scans, next, badToken(err)
}
