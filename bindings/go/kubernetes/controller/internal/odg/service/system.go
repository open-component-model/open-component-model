package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
)

// TriagePolicies are the stored triage policies and the one in force.
type TriagePolicies struct{ *core }

// List returns every stored triage policy, oldest first.
func (s TriagePolicies) List(ctx context.Context, p auth.Principal) ([]store.TriagePolicy, error) {
	if _, err := scopeOf(p, readers); err != nil {
		return nil, err
	}
	return s.store.ListTriagePolicies(ctx)
}

// Activate asks for a stored triage policy to be put in force and returns the operation
// that does it. Nothing is assessed here: the operation is run by whoever claims it, the
// scheduler of the service. Another activation that is pending or running is a conflict.
func (s TriagePolicies) Activate(ctx context.Context, p auth.Principal, hash string) (*store.Operation, error) {
	if _, err := scopeOf(p, admins); err != nil {
		return nil, err
	}
	operation, err := s.store.ActivateTriagePolicy(ctx, hash, p.Actor(), telemetry.Traceparent(ctx))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, notFoundf("no triage policy with hash %q is stored", hash)
	case errors.Is(err, store.ErrOperationActive):
		return nil, conflictf("another activation of a triage policy is pending or running")
	case err != nil:
		return nil, err
	}
	return operation, nil
}

// Operations is the long-running work of the service. It concerns the service as a
// whole: a principal sees it when a tenant pattern of the request matches the empty
// tenant.
type Operations struct{ *core }

// OperationFilter selects operations. An empty field does not restrict.
type OperationFilter struct {
	Kinds  []store.OperationKind
	States []store.OperationState
}

// List returns one page of the operations, newest first; nothing for a principal that
// does not see the empty tenant.
func (s Operations) List(ctx context.Context, p auth.Principal, f OperationFilter, page store.Page) ([]store.Operation, string, error) {
	scope, err := scopeOf(p, readers)
	if err != nil {
		return nil, "", err
	}
	if !scope.Matches("") {
		// Nothing is read for a principal that does not see the service as a whole.
		return []store.Operation{}, "", nil
	}
	operations, next, err := s.store.ListOperations(ctx, store.OperationFilter{Kinds: f.Kinds, States: f.States}, page)
	return operations, next, badToken(err)
}

// Get returns an operation.
func (s Operations) Get(ctx context.Context, p auth.Principal, id int64) (*store.Operation, error) {
	scope, err := scopeOf(p, readers)
	if err != nil {
		return nil, err
	}
	if !scope.Matches("") {
		return nil, notFoundf("operation %d does not exist", id)
	}
	operation, err := s.store.GetOperation(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFoundf("operation %d does not exist", id)
	}
	return operation, err
}

// Scanners are the configured scanners.
type Scanners struct{ *core }

// Scanner is a configured scanner with what this process observed of it, what the
// processes of the service recorded about it, and the size of its lane of the queue.
//
// A scanner that has not answered this process yet (Status.Known is false: the process
// started while it was down) carries in Status.Capabilities the version, finding
// types, resource types and target kinds that are kept as its declaration, when a
// process of the service ever was answered by it. Status.Healthy stays false and
// Status.SucceededAt zero. Scans are planned on that declaration as well (see
// scanners.Registry.Select): the tasks of such a scanner wait until it is back.
type Scanner struct {
	scanners.Listed

	// State is what the processes of the service recorded: the vulnerability database
	// a re-match wave was started for, when the change feed was last read, and what
	// the scanner declared last.
	State store.ScannerState
	// Pending, Running, Waiting and Failed count the scan tasks for the scanner by
	// state, over the whole queue: the tasks that have it scan an artifact. The tasks
	// of its write-back lane (store.TaskWriteback) are not among them: they are no
	// scans, and what is still to be written back is not said per scanner here (the
	// API has no member for it) but per finding (Finding.Writeback) and by the metrics
	// of the dispatcher.
	Pending int64
	Running int64
	Waiting int64
	Failed  int64
}

// List returns the scanners of the configuration, in its order.
func (s Scanners) List(ctx context.Context, p auth.Principal) ([]Scanner, error) {
	if _, err := scopeOf(p, everyone); err != nil {
		return nil, err
	}
	counts, err := s.store.CountByState(ctx)
	if err != nil {
		return nil, err
	}
	listed, err := s.declaredScanners(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]Scanner, 0, len(listed))
	for _, entry := range listed {
		scanner := Scanner{Listed: entry}
		if scanner.State, err = s.store.GetScannerState(ctx, entry.Name); err != nil {
			return nil, err
		}
		for _, count := range counts {
			if count.Scanner != entry.Name || count.Kind == store.TaskWriteback {
				continue
			}
			switch count.State {
			case store.TaskPending:
				scanner.Pending += count.Count
			case store.TaskRunning:
				scanner.Running += count.Count
			case store.TaskWaiting:
				scanner.Waiting += count.Count
			case store.TaskFailed:
				scanner.Failed += count.Count
			}
		}
		result = append(result, scanner)
	}
	return result, nil
}

// PushOnlyScanner is a scanner that only pushes reports: an entry of the configuration
// without endpoint. Nothing is asked of it, so there is nothing to say about it that
// List says about a scanner, and it declares nothing.
type PushOnlyScanner struct {
	Name string
	// FindingTypes are the finding types the service has assessed findings of that the
	// scanner pushed, sorted; empty, never nil, before the first. They are what stands
	// in for the finding types another scanner declares. A type is listed whichever
	// tenant's usage the finding is about, and stays listed when the finding is
	// resolved.
	//
	// They are read from the summaries of the resources and kept for PushedTypesAge:
	// a report another process of the service committed shows that much later. A
	// report this process commits shows at once.
	FindingTypes []scan.FindingType
}

// PushedTypesAge is how long a process answers from what it last read as the finding
// types of the scanners that only push (PushOnlyScanner.FindingTypes).
const PushedTypesAge = 30 * time.Second

// pushedTypes holds the finding types per scanner that only pushes, as last read.
type pushedTypes struct {
	mu     sync.Mutex
	types  map[string][]scan.FindingType
	readAt time.Time
}

// get returns the finding types per scanner, reading them with read when there are
// none yet, they are older than PushedTypesAge, or they were forgotten. A read that
// fails is not kept. Callers that ask during a read wait for it.
func (c *pushedTypes) get(read func() (map[string][]scan.FindingType, error)) (map[string][]scan.FindingType, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.readAt.IsZero() && time.Since(c.readAt) < PushedTypesAge {
		return c.types, nil
	}
	types, err := read()
	if err != nil {
		return nil, err
	}
	c.types, c.readAt = types, time.Now()
	return types, nil
}

// forget makes the next get read again. It waits for a read that is under way, whose
// result may be older than what the caller knows.
func (c *pushedTypes) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readAt = time.Time{}
}

// PushOnly returns the scanners that only push reports, in the order of the
// configuration. Reports are accepted under their names (Reports.Ingest,
// Reports.IngestSARIF).
func (s Scanners) PushOnly(ctx context.Context, p auth.Principal) ([]PushOnlyScanner, error) {
	if _, err := scopeOf(p, everyone); err != nil {
		return nil, err
	}
	names := s.scanners.PushOnly()
	if len(names) == 0 {
		return nil, nil
	}
	types, err := s.pushed.get(func() (map[string][]scan.FindingType, error) {
		return s.store.SummarisedTypes(ctx, names)
	})
	if err != nil {
		return nil, err
	}
	result := make([]PushOnlyScanner, 0, len(names))
	for _, name := range names {
		pushed := PushOnlyScanner{Name: name, FindingTypes: types[name]}
		if pushed.FindingTypes == nil {
			pushed.FindingTypes = []scan.FindingType{}
		}
		result = append(result, pushed)
	}
	return result, nil
}

// declaredScanners returns the scanners of the configuration with what each declared
// last: what it answered this process, or, for one that has not answered it yet, what
// is kept as its declaration by now (see Scanner).
func (c *core) declaredScanners(ctx context.Context) ([]scanners.Listed, error) {
	if _, err := c.scanners.Recall(ctx); err != nil {
		return nil, err
	}
	return c.scanners.List(), nil
}

// ResourceReports are what scan policies report about the resources they select.
type ResourceReports struct{ *core }

// ReportFilter selects resource reports. One of PolicyID, Tenant and OriginCluster is
// required.
type ReportFilter struct {
	PolicyID string
	// Tenant selects the reports of the policies of exactly this tenant; a tenant the
	// principal does not see has none.
	Tenant *string
	// OriginCluster, OriginNamespace and OriginName select the reports of the policies
	// mirrored from custom resources; the latter two narrow the first.
	OriginCluster   string
	OriginNamespace string
	OriginName      string
}

// List returns one page of the reports of the scan policies the principal sees, ordered
// by policy and resource.
func (s ResourceReports) List(ctx context.Context, p auth.Principal, f ReportFilter, page store.Page) ([]store.PolicyResource, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if f.PolicyID == "" && f.Tenant == nil && f.OriginCluster == "" {
		return nil, "", invalidf("at least one of policy_id, tenant and origin_cluster is required")
	}
	if f.OriginCluster == "" && (f.OriginNamespace != "" || f.OriginName != "") {
		return nil, "", invalidf("origin_namespace and origin_name narrow origin_cluster, which is not given")
	}
	reports, next, err := s.store.ListPolicyResources(ctx, store.PolicyResourceFilter{
		Visible:         narrowed(scope, visible, f.Tenant),
		PolicyID:        f.PolicyID,
		OriginCluster:   f.OriginCluster,
		OriginNamespace: f.OriginNamespace,
		OriginName:      f.OriginName,
	}, page)
	return reports, next, badToken(err)
}

// Get returns the report of one resource a scan policy of a tenant the principal sees
// selects at present.
func (s ResourceReports) Get(ctx context.Context, p auth.Principal, policyID string, resourceID int64) (*store.PolicyResource, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	report, err := s.store.GetPolicyResource(ctx, policyID, resourceID, visible)
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFoundf("scan policy %q does not select resource %d", policyID, resourceID)
	}
	return report, err
}
