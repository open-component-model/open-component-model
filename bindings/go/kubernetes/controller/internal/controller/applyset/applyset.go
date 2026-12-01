package applyset

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Compile-time check that ApplySet implements Interface.
var _ Interface = (*ApplySet)(nil)

// Interface defines server-side apply and pruning operations with KEP-3659 ApplySet
// membership tracking. It is implemented by ApplySet struct and is intentionally stateless:
// each method is a pure function of its inputs, with no internal state carried between
// calls. The caller is responsible for orchestrating the workflow correctly: calling
// Project() to get union metadata, patching the parent object with that metadata before
// apply/prune, passing the correct PruneScope from Project() to Prune(), and shrinking
// parent annotations after successful prune. Hopefully this design will make it easier
// for callers to implement custom workflows around the core functionality.
type Interface interface {
	// Project computes metadata as union of current resources + parent annotations.
	// Returns GKs/namespaces from both batch AND parent memory (for prune scope).
	// Returns error if RESTMapping fails for any resource.
	Project(resources []Resource) (Metadata, error)

	// Apply runs SSA on resources. Returns the apply result.
	// Caller should use Project() output for prune scope, not Apply() output.
	Apply(ctx context.Context, resources []Resource, mode ApplyMode) (*ApplyResult, error)

	// Prune deletes orphaned resources (those with applyset label but not in KeepUIDs).
	// Pass Project().PruneScope() to search both current batch locations AND parent memory.
	Prune(ctx context.Context, opts PruneOptions) (*PruneResult, error)
}

// Resource is an input to Apply.
type Resource struct {
	// ID is a stable identifier provided by the controller (e.g., "deployment" or "workers-0").
	ID string
	// Object is the desired state to apply (GVK/ns/name must be set correctly by the caller).
	Object *unstructured.Unstructured
	// CurrentRevision optionally carries the resourceVersion from the controller's GET.
	// If set, ApplyResultItem.Changed will be false when SSA returns the same RV; if empty,
	// every apply is treated as changed for reporting.
	CurrentRevision string
	// SkipApply excludes the resource from SSA and from the current GK/namespace set.
	// Prune relies on the parent annotation "memory" from previous reconciles to
	// delete these resources if they were previously applied. Use for includeWhen=false.
	SkipApply bool
}

// ApplyMode controls Apply behavior.
type ApplyMode struct {
	Concurrency int // 0 = len(resources)
}

// PruneOptions controls Prune behavior.
type PruneOptions struct {
	// KeepUIDs are UIDs of resources that should NOT be pruned.
	// Typically from ApplyResult.ObservedUIDs().
	KeepUIDs sets.Set[types.UID]
	// Scope defines GKs and namespaces to prune from.
	// Use Metadata.PruneScope() to get the scope from Project() output.
	// Pass the superset scope (union of batch + parent) to ensure
	// prune finds all orphans.
	Scope *PruneScope
	// Concurrency limits parallel delete operations. 0 = len(candidates).
	Concurrency int
	// PropagationPolicy is passed to every delete. Nil uses the API server's default.
	PropagationPolicy *metav1.DeletionPropagation
}

// PruneScope defines the search space for orphan detection.
type PruneScope struct {
	GroupKinds sets.Set[schema.GroupKind]
	Namespaces sets.Set[string] // required for namespace-scoped RBAC compatibility
}

func (p PruneScope) String() string {
	return fmt.Sprintf("PruneScope{GroupKinds:%v, Namespaces:%v}", p.GroupKinds.UnsortedList(), p.Namespaces.UnsortedList())
}

// Metadata contains the computed ApplySet state.
// Controller decides how to store it (annotations, labels, status, etc).
type Metadata struct {
	ID                   string
	Tooling              string
	GroupKinds           sets.Set[schema.GroupKind]
	AdditionalNamespaces sets.Set[string] // excludes parent namespace per KEP-3659
}

// GroupKindsString returns GKs as comma-separated "Kind.group" for KEP-3659 annotation.
func (m Metadata) GroupKindsString() string {
	var gkStrings []string
	for gk := range m.GroupKinds {
		if gk.Group == "" {
			gkStrings = append(gkStrings, gk.Kind)
		} else {
			gkStrings = append(gkStrings, fmt.Sprintf("%s.%s", gk.Kind, gk.Group))
		}
	}
	sort.Strings(gkStrings)
	return strings.Join(gkStrings, ",")
}

// NamespacesString returns namespaces as comma-separated for KEP-3659 annotation.
func (m Metadata) NamespacesString() string {
	nsList := m.AdditionalNamespaces.UnsortedList()
	sort.Strings(nsList)
	return strings.Join(nsList, ",")
}

// Labels returns the KEP-3659 parent labels.
func (m Metadata) Labels() map[string]string {
	return map[string]string{
		ApplySetParentIDLabel: m.ID,
	}
}

// Annotations returns the KEP-3659 parent annotations.
func (m Metadata) Annotations() map[string]string {
	return map[string]string{
		ApplySetToolingAnnotation:              m.Tooling,
		ApplySetGKsAnnotation:                  m.GroupKindsString(),
		ApplySetAdditionalNamespacesAnnotation: m.NamespacesString(),
	}
}

// PruneScope returns a PruneScope from this Metadata for use with Prune().
// Note: This only includes AdditionalNamespaces. Prune() will fall back to
// parent namespace if the scope is empty.
func (m Metadata) PruneScope() *PruneScope {
	return &PruneScope{
		GroupKinds: m.GroupKinds.Clone(),
		Namespaces: m.AdditionalNamespaces.Clone(),
	}
}

// Config for creating an ApplySet.
type Config struct {
	Client client.Client
	// Reader reads the applied objects by name for conflict detection, as Client's identity. It must read live: a
	// cache needs an informer per applied kind, which requires the watch permission and holds every object of that
	// kind in memory. Required by Apply, and never defaulted to Client, which may be cached.
	Reader client.Reader
	// Members optionally spares Reader the applied objects a member cache shows as members of this ApplySet.
	Members         MemberLister
	RESTMapper      meta.RESTMapper
	Log             logr.Logger
	ParentNamespace string // fallback namespace for namespaced resources without namespace set
}

// applyEntry pairs a Resource with its resolved RESTMapping for apply.
type applyEntry struct {
	resource Resource
	mapping  *meta.RESTMapping
}

// New creates an ApplySet for a specific parent (instance).
// Parent GKNN (name, namespace, kind, group) is used to generate the ApplySet ID per KEP-3659.
// Namespaces for pruning are derived from resources passed to Apply.
func New(cfg Config, parent interface {
	metav1.Object
	schema.ObjectKind
},
) *ApplySet {
	applySetID := ID(parent)
	return &ApplySet{
		client:            cfg.Client,
		reader:            cfg.Reader,
		members:           cfg.Members,
		restMapper:        cfg.RESTMapper,
		log:               cfg.Log,
		applySetID:        applySetID,
		labelSelector:     fmt.Sprintf("%s=%s", ApplysetPartOfLabel, applySetID),
		parentNamespace:   cfg.ParentNamespace,
		parentAnnotations: maps.Clone(parent.GetAnnotations()),
	}
}

// ApplySet implements Interface for server-side apply with membership tracking.
type ApplySet struct {
	client            client.Client
	reader            client.Reader
	members           MemberLister
	restMapper        meta.RESTMapper
	log               logr.Logger
	applySetID        string
	labelSelector     string
	parentNamespace   string
	parentAnnotations map[string]string
}

// Project computes metadata as union of current resources + parent annotations.
// This gives the full scope needed for pruning (current batch + memory of previous reconciles).
func (a *ApplySet) Project(resources []Resource) (Metadata, error) {
	gks := sets.New[schema.GroupKind]()
	namespaces := sets.New[string]()

	// Collect GKs and namespaces from current resources
	for _, r := range resources {
		if r.SkipApply {
			continue
		}
		gvk := r.Object.GroupVersionKind()
		gks.Insert(gvk.GroupKind())

		mapping, err := a.restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return Metadata{}, fmt.Errorf("RESTMapping failed for %v: %w", gvk, err)
		}
		if ns, ok := a.resolvedNamespace(mapping, r.Object); ok && ns != a.parentNamespace {
			namespaces.Insert(ns)
		}
	}

	// Union with parent annotations (memory from previous reconciles)
	parentGKs, parentNamespaces := a.parentAnnotationSets()
	for gk := range parentGKs {
		gks.Insert(gk)
	}
	for ns := range parentNamespaces {
		namespaces.Insert(ns)
	}

	return a.buildMetadata(gks, namespaces), nil
}

// Apply runs SSA on all resources.
// Caller should call Prune separately after Apply succeeds, using Project() output for scope.
func (a *ApplySet) Apply(ctx context.Context, resources []Resource, mode ApplyMode) (*ApplyResult, error) {
	if a.reader == nil {
		return nil, errors.New("apply needs a reader for conflict detection")
	}

	result := &ApplyResult{}

	// Resources with resolved mappings, ready to apply
	toApply := make([]applyEntry, 0, len(resources))

	for _, r := range resources {
		// SkipApply resources may have nil Object (unresolved), skip entirely
		if r.SkipApply {
			continue
		}

		gvk := r.Object.GroupVersionKind()

		mapping, err := a.restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return nil, fmt.Errorf("failed to get REST mapping for %v: %w", gvk, err)
		}

		// Membership labels are injected just-in-time inside applyResource.
		toApply = append(toApply, applyEntry{resource: r, mapping: mapping})
	}

	// Conflict detection reads only the objects being applied, never every member of their kinds.
	conflicts, cachedUIDs, err := a.detectConflicts(ctx, toApply)
	if err != nil {
		return nil, fmt.Errorf("conflict detection failed: %w", err)
	}

	// Apply resources
	concurrency := mode.Concurrency
	if concurrency <= 0 {
		concurrency = len(toApply)
	}
	if concurrency == 0 {
		concurrency = 1
	}

	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(concurrency)

	var mu sync.Mutex
	applyOptions := metav1.ApplyOptions{
		FieldManager: FieldManager,
		Force:        true,
	}

	for _, entry := range toApply {
		eg.Go(func() error {
			// Check pre-computed conflict map before applying.
			lookupNamespace := ""
			if entry.mapping.Scope.Name() == meta.RESTScopeNameNamespace {
				lookupNamespace = a.resolveNamespace(entry.resource.Object.GetNamespace())
			}
			key := conflictKey{
				gvk:       entry.resource.Object.GroupVersionKind(),
				namespace: lookupNamespace,
				name:      entry.resource.Object.GetName(),
			}
			var item ApplyResultItem
			if ownerID, found := conflicts[key]; found {
				item = a.conflictItem(entry, key, ownerID)
			} else {
				item = a.applyCached(egCtx, entry, key, cachedUIDs[key], applyOptions)
			}
			mu.Lock()
			result.Applied = append(result.Applied, item)
			mu.Unlock()
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return result, err
	}

	return result, nil
}

// Prune deletes orphaned resources (those with applyset label but not in KeepUIDs).
func (a *ApplySet) Prune(ctx context.Context, opts PruneOptions) (*PruneResult, error) {
	var scopeGKs sets.Set[schema.GroupKind]
	var scopeNamespaces sets.Set[string]
	if opts.Scope != nil {
		scopeGKs = opts.Scope.GroupKinds
		scopeNamespaces = opts.Scope.Namespaces.Clone()
	}

	// Always include parent namespace in prune scope
	if scopeNamespaces == nil {
		scopeNamespaces = sets.New[string]()
	}
	if a.parentNamespace != "" {
		scopeNamespaces.Insert(a.parentNamespace)
	} else {
		scopeNamespaces.Insert(metav1.NamespaceDefault)
	}

	// Convert GKs to RESTMappings
	pruneMappings := make([]*meta.RESTMapping, 0, len(scopeGKs))
	for gk := range scopeGKs {
		mapping, err := a.restMapper.RESTMapping(gk)
		if err != nil {
			return nil, fmt.Errorf("RESTMapping failed for %v: %w", gk, err)
		}
		pruneMappings = append(pruneMappings, mapping)
	}

	// List and delete orphans
	pruned, err := a.prune(ctx, pruneMappings, scopeNamespaces, opts)
	if err != nil {
		return nil, err
	}

	return &PruneResult{Pruned: pruned}, nil
}

func (a *ApplySet) applyResource(
	ctx context.Context,
	r Resource,
	mapping *meta.RESTMapping,
	options metav1.ApplyOptions,
) ApplyResultItem {
	item := ApplyResultItem{ID: r.ID}

	// Inject applyset membership label (required for prune to find managed resources).
	labels := r.Object.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[ApplysetPartOfLabel] = a.applySetID
	r.Object.SetLabels(labels)

	// Set namespace for namespaced resources
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		r.Object.SetNamespace(a.resolveNamespace(r.Object.GetNamespace()))
	}

	// Desired reflects what we're actually sending (with label injected)
	item.Desired = r.Object.DeepCopy()

	// Apply using controller-runtime client with Server-Side Apply
	applyOptions := []client.ApplyOption{
		client.ForceOwnership,
		client.FieldOwner(options.FieldManager),
	}

	err := a.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(r.Object), applyOptions...)
	if err != nil {
		item.Error = err
		a.log.V(2).Info("apply failed",
			"id", r.ID,
			"gvr", mapping.Resource.String(),
			"namespace", r.Object.GetNamespace(),
			"name", r.Object.GetName(),
			"objectGVK", r.Object.GroupVersionKind().String(),
			"error", err,
		)
		return item
	}

	item.Observed = r.Object
	// Compare with revision passed by controller (from their GET for CEL evaluation)
	item.Changed = r.CurrentRevision == "" || r.Object.GetResourceVersion() != r.CurrentRevision

	a.log.V(2).Info("applied resource",
		"id", r.ID,
		"gvr", mapping.Resource.String(),
		"name", r.Object.GetName(),
		"namespace", r.Object.GetNamespace(),
		"changed", item.Changed,
	)

	return item
}

// conflictKey identifies a resource for conflict map lookups.
type conflictKey struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

// detectConflicts finds the applied resources that already belong to a different ApplySet, checking each
// (GVK, namespace) in parallel.
//
// It returns the owning ApplySet ID of every conflict, and the UID the member cache saw for each applied resource it
// vouched for as this ApplySet's own.
func (a *ApplySet) detectConflicts(ctx context.Context, entries []applyEntry) (map[conflictKey]string, map[conflictKey]types.UID, error) {
	type listTask struct {
		gvk       schema.GroupVersionKind
		namespace string
	}
	tasks := make(map[listTask][]conflictKey)
	for _, e := range entries {
		ns := ""
		if e.mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			ns = a.resolveNamespace(e.resource.Object.GetNamespace())
		}
		task := listTask{gvk: e.resource.Object.GroupVersionKind(), namespace: ns}
		tasks[task] = append(tasks[task], conflictKey{gvk: task.gvk, namespace: ns, name: e.resource.Object.GetName()})
	}

	conflicts := make(map[conflictKey]string)
	cachedUIDs := make(map[conflictKey]types.UID)
	var mu sync.Mutex

	eg, egCtx := errgroup.WithContext(ctx)
	for task, applied := range tasks {
		eg.Go(func() error {
			owners, uids, err := a.ownersOf(egCtx, task.gvk, task.namespace, applied)
			if err != nil {
				if task.namespace != "" {
					return fmt.Errorf("conflict detection list %v in %s: %w", task.gvk, task.namespace, err)
				}
				return fmt.Errorf("conflict detection list %v: %w", task.gvk, err)
			}

			mu.Lock()
			defer mu.Unlock()
			for _, key := range applied {
				if ownerID := owners[key]; ownerID != "" && ownerID != a.applySetID {
					conflicts[key] = ownerID
				}
			}
			maps.Copy(cachedUIDs, uids)
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}

	return conflicts, cachedUIDs, nil
}

// ownersOf returns the owning ApplySet of each applied key of a kind in a namespace, and the UID the member cache saw
// for each key it shows as this ApplySet's own. Every other key is read live by name with Reader: the cache lags and
// reads as the controller, while Apply forces ownership.
func (a *ApplySet) ownersOf(ctx context.Context, gvk schema.GroupVersionKind, namespace string, applied []conflictKey) (map[conflictKey]string, map[conflictKey]types.UID, error) {
	cached := a.cachedMembers(ctx, gvk, namespace)
	owners := make(map[conflictKey]string, len(applied))
	uids := make(map[conflictKey]types.UID)
	for _, key := range applied {
		if member, ok := cached[key]; ok && member.ownerID == a.applySetID {
			owners[key] = a.applySetID
			uids[key] = member.uid
			continue
		}

		ownerID, err := a.liveOwner(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		owners[key] = ownerID
	}

	return owners, uids, nil
}

// liveOwner reads the ApplySet the object at key belongs to with Reader, or "" if there is none. A read by name is a
// single key on the API server and needs only the list permission.
func (a *ApplySet) liveOwner(ctx context.Context, key conflictKey) (string, error) {
	live := newMemberList(key.gvk)
	opts := []client.ListOption{client.MatchingFields{"metadata.name": key.name}}
	if key.namespace != "" {
		opts = append(opts, client.InNamespace(key.namespace))
	}
	if err := a.reader.List(ctx, live, opts...); err != nil {
		return "", fmt.Errorf("read %s: %w", key.name, err)
	}
	for i := range live.Items {
		if member := membershipOf(&live.Items[i]); member.name == key.name {
			return member.ownerID, nil
		}
	}

	return "", nil
}

// cachedMembers returns the members the member cache holds of a kind in a namespace, or nil while it cannot answer.
func (a *ApplySet) cachedMembers(ctx context.Context, gvk schema.GroupVersionKind, namespace string) map[conflictKey]membership {
	if a.members == nil {
		return nil
	}

	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	cached := newMemberList(gvk)
	synced, err := a.members.ListSynced(ctx, cached, opts...)
	if err != nil {
		a.log.V(1).Info("reading the applied objects live after the member cache failed", "gvk", gvk.String(), "error", err)
		return nil
	}
	if !synced {
		return nil
	}

	members := make(map[conflictKey]membership, len(cached.Items))
	for i := range cached.Items {
		member := membershipOf(&cached.Items[i])
		members[conflictKey{gvk: gvk, namespace: member.namespace, name: member.name}] = member
	}

	return members
}

func newMemberList(gvk schema.GroupVersionKind) *metav1.PartialObjectMetadataList {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))

	return list
}

// membership is what conflict detection reads from an ApplySet member, and all the member cache keeps of it.
type membership struct {
	namespace string
	name      string
	uid       types.UID
	ownerID   string
}

func membershipOf(obj metav1.Object) membership {
	return membership{
		namespace: obj.GetNamespace(),
		name:      obj.GetName(),
		uid:       obj.GetUID(),
		ownerID:   obj.GetLabels()[ApplysetPartOfLabel],
	}
}

// conflictItem reports that the applied resource at key belongs to the ApplySet ownerID.
func (a *ApplySet) conflictItem(entry applyEntry, key conflictKey, ownerID string) ApplyResultItem {
	a.log.V(2).Info("applyset conflict detected",
		"id", entry.resource.ID,
		"name", key.name,
		"namespace", key.namespace,
		"gvk", key.gvk.String(),
		"existingApplySetID", ownerID,
		"desiredApplySetID", a.applySetID,
	)

	return ApplyResultItem{
		ID: entry.resource.ID,
		Error: &ApplySetConflictError{
			ResourceName:      key.name,
			ResourceNamespace: key.namespace,
			ResourceGVK:       key.gvk.String(),
			CurrentApplySetID: ownerID,
			DesiredApplySetID: a.applySetID,
		},
	}
}

// applyCached applies a resource. If the member cache vouched for it as this ApplySet's own, the apply carries the UID
// the cache saw, so that it fails instead of taking over an object deleted or recreated since. The object is then
// read live and handled like one the cache did not know, so a cache that never catches up cannot block it.
func (a *ApplySet) applyCached(ctx context.Context, entry applyEntry, key conflictKey, cachedUID types.UID, options metav1.ApplyOptions) ApplyResultItem {
	if cachedUID == "" {
		return a.applyResource(ctx, entry.resource, entry.mapping, options)
	}

	entry.resource.Object.SetUID(cachedUID)
	item := a.applyResource(ctx, entry.resource, entry.mapping, options)
	if !uidRejected(item.Error) {
		return item
	}

	entry.resource.Object.SetUID("")
	ownerID, err := a.liveOwner(ctx, key)
	if err != nil {
		item.Error = fmt.Errorf("conflict detection: %w", err)
		return item
	}
	if ownerID != "" && ownerID != a.applySetID {
		return a.conflictItem(entry, key, ownerID)
	}

	return a.applyResource(ctx, entry.resource, entry.mapping, options)
}

// uidRejected reports whether the API server rejected an apply for the UID it carried: a conflict when no object
// exists, or an immutable metadata.uid when another object has the name.
func uidRejected(err error) bool {
	if apierrors.IsConflict(err) {
		return true
	}
	var status apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}

	return slices.ContainsFunc(status.Status().Details.Causes, func(cause metav1.StatusCause) bool {
		return cause.Field == "metadata.uid"
	})
}

func (a *ApplySet) resolvedNamespace(mapping *meta.RESTMapping, obj *unstructured.Unstructured) (string, bool) {
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return "", false
	}
	return a.resolveNamespace(obj.GetNamespace()), true
}

func (a *ApplySet) resolveNamespace(ns string) string {
	if ns == "" {
		ns = a.parentNamespace
	}
	if ns == "" {
		ns = metav1.NamespaceDefault
	}
	return ns
}

func (a *ApplySet) prune(
	ctx context.Context,
	mappings []*meta.RESTMapping,
	namespaces sets.Set[string],
	opts PruneOptions,
) ([]PruneResultItem, error) {
	keepUIDs, concurrency := opts.KeepUIDs, opts.Concurrency
	var deleteOpts []client.DeleteOption
	if opts.PropagationPolicy != nil {
		deleteOpts = append(deleteOpts, client.PropagationPolicy(*opts.PropagationPolicy))
	}

	// Track candidates for deletion
	type pruneCandidate struct {
		obj *unstructured.Unstructured
		gvk schema.GroupVersionKind
	}

	// Build list tasks
	type listTask struct {
		gvk       schema.GroupVersionKind
		namespace string // empty for cluster-scoped
		scoped    bool
	}
	var tasks []listTask
	for _, mapping := range mappings {
		gvk := mapping.GroupVersionKind
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			for ns := range namespaces {
				tasks = append(tasks, listTask{gvk: gvk, namespace: ns, scoped: true})
			}
		} else {
			tasks = append(tasks, listTask{gvk: gvk, scoped: false})
		}
	}

	// List resources in parallel
	var listMu sync.Mutex
	var candidates []pruneCandidate

	listGroup, listCtx := errgroup.WithContext(ctx)
	if concurrency > 0 {
		listGroup.SetLimit(concurrency)
	}

	// Parse label selector
	labelSelector, err := labels.Parse(a.labelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to parse label selector: %w", err)
	}

	for _, task := range tasks {
		listGroup.Go(func() error {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(task.gvk.GroupVersion().WithKind(task.gvk.Kind + "List"))

			listOpts := &client.ListOptions{
				LabelSelector: labelSelector,
			}
			if task.scoped {
				listOpts.Namespace = task.namespace
			}

			err := a.client.List(listCtx, list, listOpts)
			if err != nil {
				if task.scoped {
					return fmt.Errorf("list %v in %s: %w", task.gvk, task.namespace, err)
				}
				return fmt.Errorf("list %v: %w", task.gvk, err)
			}

			var local []pruneCandidate
			for i := range list.Items {
				obj := &list.Items[i]
				if !keepUIDs.Has(obj.GetUID()) {
					local = append(local, pruneCandidate{obj: obj, gvk: task.gvk})
				}
			}

			listMu.Lock()
			candidates = append(candidates, local...)
			listMu.Unlock()
			return nil
		})
	}
	if err := listGroup.Wait(); err != nil {
		return nil, err
	}

	// Delete candidates concurrently
	if concurrency <= 0 {
		concurrency = len(candidates)
	}
	if concurrency == 0 {
		concurrency = 1
	}

	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(concurrency)

	var mu sync.Mutex
	var results []PruneResultItem

	for _, c := range candidates {
		eg.Go(func() error {
			// A terminating object is still pending, deleting it again until it is gone only adds API calls.
			if c.obj.GetDeletionTimestamp() != nil {
				mu.Lock()
				results = append(results, PruneResultItem{Object: c.obj})
				mu.Unlock()
				return nil
			}

			err := a.client.Delete(egCtx, c.obj, deleteOpts...)
			if err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete %s/%s: %w", c.obj.GetNamespace(), c.obj.GetName(), err)
			}

			mu.Lock()
			results = append(results, PruneResultItem{Object: c.obj})
			mu.Unlock()

			a.log.V(2).Info("pruned resource",
				"name", c.obj.GetName(),
				"namespace", c.obj.GetNamespace(),
				"gvk", c.obj.GroupVersionKind().String(),
			)
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return results, nil
}

func (a *ApplySet) parentAnnotationSets() (sets.Set[schema.GroupKind], sets.Set[string]) {
	gks := sets.New[schema.GroupKind]()
	namespaces := sets.New[string]()

	if len(a.parentAnnotations) == 0 {
		return gks, namespaces
	}

	// Parse GKs from standard KEP annotation
	if raw := a.parentAnnotations[ApplySetGKsAnnotation]; raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			parts := strings.SplitN(entry, ".", 2)
			gk := schema.GroupKind{Kind: parts[0]}
			if len(parts) == 2 {
				gk.Group = parts[1]
			}
			if gk.Kind != "" {
				gks.Insert(gk)
			}
		}
	}

	if raw := a.parentAnnotations[ApplySetAdditionalNamespacesAnnotation]; raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			namespaces.Insert(entry)
		}
	}

	return gks, namespaces
}

func (a *ApplySet) buildMetadata(
	gks sets.Set[schema.GroupKind],
	additionalNamespaces sets.Set[string],
) Metadata {
	return Metadata{
		ID:                   a.applySetID,
		Tooling:              ToolingID(),
		GroupKinds:           gks.Clone(),
		AdditionalNamespaces: additionalNamespaces.Clone(),
	}
}

// ID computes an ApplySet identifier for a given parent object.
// Format: applyset-<base64(sha256(<name>.<namespace>.<kind>.<group>))>-v1
// This follows the KEP-3659 specification using GKNN (name, namespace, kind, group).
func ID(parent interface {
	metav1.Object
	schema.ObjectKind
},
) string {
	unencoded := strings.Join([]string{
		parent.GetName(),
		parent.GetNamespace(),
		parent.GroupVersionKind().Kind,
		parent.GroupVersionKind().Group,
	}, ApplySetIDPartDelimiter)
	hashed := sha256.Sum256([]byte(unencoded))
	b64 := base64.RawURLEncoding.EncodeToString(hashed[:])
	return fmt.Sprintf(V1ApplySetIdFormat, b64)
}
