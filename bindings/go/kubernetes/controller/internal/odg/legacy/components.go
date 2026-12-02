package legacy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// versionGreatest is the version that stands for the newest one.
const versionGreatest = "greatest"

// defaultMaxVersions is how many versions GET /ocm/component/versions returns.
const defaultMaxVersions = 5

// The values of the populate parameter of GET /ocm/component/dependencies.
const (
	populateAll        = "all"
	populateReferences = "componentReferences"
)

// descriptorScheme converts descriptors to their v2 form whatever access types they
// use.
var descriptorScheme = ocmruntime.NewScheme(ocmruntime.WithAllowUnknown())

// repositoryOf returns the specification of the OCM repository a component is read
// from: the repository of the scan policy for that component that was changed last, or,
// for a component only other components reference, the repository the resource of that
// component seen last was resolved from. Only what the principal sees counts; a
// component nothing names is not found.
func (a *API) repositoryOf(ctx context.Context, p auth.Principal, component string) ([]byte, error) {
	policies, err := a.policies(ctx, p)
	if err != nil {
		return nil, err
	}
	var newest *policyRepository
	for i := range policies {
		candidate := &policies[i]
		if candidate.component != component || len(candidate.repository) == 0 {
			continue
		}
		if newest == nil || candidate.policy.UpdatedAt.After(newest.policy.UpdatedAt) {
			newest = candidate
		}
	}
	if newest != nil {
		return newest.repository, nil
	}

	var seenLast *store.TrackedResource
	page := store.Page{Size: store.MaxPageSize}
	for {
		resources, next, err := a.services.Inventory.List(ctx, p, service.ResourceFilter{ComponentName: component}, page)
		if err != nil {
			return nil, err
		}
		for i := range resources {
			if len(resources[i].Repository) == 0 {
				continue
			}
			if seenLast == nil || resources[i].LastSeenAt.After(seenLast.LastSeenAt) {
				seenLast = &resources[i]
			}
		}
		if next == "" {
			break
		}
		page.Token = next
	}
	if seenLast == nil {
		return nil, notFoundf("component_name=%s not found", pythonRepr(component))
	}
	return seenLast.Repository, nil
}

// pythonRepr quotes a string the way the messages of odg-core show one.
func pythonRepr(s string) string {
	return "'" + s + "'"
}

// componentVersion is the component version a request names.
type componentVersion struct {
	repository []byte
	name       string
	version    string
}

// componentVersionOf reads the component_name and version parameters, finds the
// repository and resolves the version "greatest".
func (a *API) componentVersionOf(ctx context.Context, in *request, versionRequired bool) (componentVersion, error) {
	name, err := in.param("component_name")
	if err != nil {
		return componentVersion{}, err
	}
	version := versionGreatest
	if versionRequired {
		if version, err = in.param("version"); err != nil {
			return componentVersion{}, err
		}
	} else if in.query.Has("version") {
		version = in.query.Get("version")
	}
	repository, err := a.repositoryOf(ctx, in.principal, name)
	if err != nil {
		return componentVersion{}, err
	}
	if version == versionGreatest {
		versions, err := a.components.Versions(ctx, repository, name)
		if err != nil {
			return componentVersion{}, err
		}
		if len(versions) == 0 {
			return componentVersion{}, notFoundf("No greatest version found for component_name=%s", pythonRepr(name))
		}
		version = versions[0]
	}
	return componentVersion{repository: repository, name: name, version: version}, nil
}

// descriptorNotFound is the error of odg-core for a component version no repository
// has.
func descriptorNotFound(name, version string) error {
	return notFoundf("Component descriptor %q in version %q not found", name, version)
}

// component serves GET /ocm/component (components.py, class Component): the descriptor
// of a component version in its v2 form. ocm_repo_url, raw, ignore_cache and
// ignore_lookup are accepted and change nothing: the repository is the one the service
// tracks the component in.
func (a *API) component(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	for _, name := range []string{"raw", "ignore_cache", "ignore_lookup"} {
		if _, err := in.flag(name); err != nil {
			return answer{}, err
		}
	}
	cv, err := a.componentVersionOf(ctx, in, false)
	if err != nil {
		return answer{}, err
	}
	desc, err := a.components.Descriptor(ctx, cv.repository, cv.name, cv.version)
	if errors.Is(err, repository.ErrNotFound) {
		return answer{}, descriptorNotFound(cv.name, cv.version)
	}
	if err != nil {
		return answer{}, err
	}
	converted, err := toV2(desc)
	if err != nil {
		return answer{}, err
	}
	return jsonAnswer(http.StatusOK, wireDescriptorOf(converted))
}

// toV2 returns a descriptor in version 2 of the component descriptor, the version
// odg-core serialises; how it is written is the business of wireDescriptorOf.
func toV2(desc *descriptor.Descriptor) (*v2.Descriptor, error) {
	converted, err := descriptor.ConvertToV2(descriptorScheme, desc)
	if err != nil {
		return nil, err
	}
	component := &converted.Component
	if component.RepositoryContexts == nil {
		component.RepositoryContexts = []*ocmruntime.Raw{}
	}
	if component.Resources == nil {
		component.Resources = []v2.Resource{}
	}
	if component.Sources == nil {
		component.Sources = []v2.Source{}
	}
	if component.References == nil {
		component.References = []v2.Reference{}
	}
	return converted, nil
}

// componentVersions serves GET /ocm/component/versions (components.py, class
// GreatestComponentVersions): the versions of a component in ascending order, the
// greatest max of them, up to and including version when it is one of them.
// version_filter, start_date and end_date are accepted and change nothing.
func (a *API) componentVersions(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	name, err := in.param("component_name")
	if err != nil {
		return answer{}, err
	}
	limit := defaultMaxVersions
	if in.query.Has("max") {
		if limit, err = strconv.Atoi(in.query.Get("max")); err != nil || limit < 0 {
			return answer{}, badRequestf("The value of the max parameter is not allowed: %s", in.query.Get("max"))
		}
	}
	repository, err := a.repositoryOf(ctx, in.principal, name)
	if err != nil {
		return answer{}, err
	}
	versions, err := a.components.Versions(ctx, repository, name)
	if err != nil {
		return answer{}, err
	}
	ascending := slices.Clone(versions)
	slices.Reverse(ascending)
	if at := slices.Index(ascending, in.query.Get("version")); at >= 0 {
		ascending = ascending[:at+1]
	}
	if limit > 0 && len(ascending) > limit {
		ascending = ascending[len(ascending)-limit:]
	}
	if ascending == nil {
		ascending = []string{}
	}
	return jsonAnswer(http.StatusOK, ascending)
}

// componentReference names a component version on the path to a dependency.
type componentReference struct {
	Name               string            `json:"name"`
	Version            string            `json:"version"`
	RepositoryContexts []*ocmruntime.Raw `json:"repositoryContexts"`
}

// populatedDependency is a dependency with everything its descriptor says about the
// component, written as odg-core writes a component.
type populatedDependency struct {
	wireComponent `json:",inline"`

	CompRef []componentReference `json:"comp_ref"`
}

// referencedDependency is a dependency named only.
type referencedDependency struct {
	componentReference `json:",inline"`

	CompRef []componentReference `json:"comp_ref"`
}

// unresolvedDependency is a component version that could not be read, as odg-core lists
// it when missing ones are to be ignored (components.py, ComponentResolutionError).
type unresolvedDependency struct {
	componentReference `json:",inline"`

	Error   string               `json:"error"`
	CompRef []componentReference `json:"comp_ref"`
}

// componentDependencies serves GET /ocm/component/dependencies (components.py, class
// ComponentDependencies): a component version and everything it references,
// transitively, each once and with a shortest path of references from the root.
//
// A reference that cannot be resolved fails the request with 422; with ignore_missing
// the answer then holds the root alone, since what is reachable beside the missing
// component version is not known.
func (a *API) componentDependencies(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	populate := populateAll
	if in.query.Has("populate") {
		populate = in.query.Get("populate")
	}
	ignoreMissing, err := in.flag("ignore_missing")
	if err != nil {
		return answer{}, err
	}
	cv, err := a.componentVersionOf(ctx, in, false)
	if err != nil {
		return answer{}, err
	}
	if populate != populateAll && populate != populateReferences {
		return answer{}, badRequestf("%s not implemented", populate)
	}

	closure, err := a.components.Closure(ctx, cv.repository, cv.name, cv.version)
	if err != nil {
		if ctx.Err() != nil {
			return answer{}, err
		}
		if !ignoreMissing {
			return answer{}, failf(http.StatusUnprocessableEntity, "%v", err)
		}
		root, rootErr := a.components.Descriptor(ctx, cv.repository, cv.name, cv.version)
		if rootErr != nil {
			if ctx.Err() != nil {
				return answer{}, rootErr
			}
			missing := componentReference{Name: cv.name, Version: cv.version, RepositoryContexts: []*ocmruntime.Raw{}}
			return jsonAnswer(http.StatusOK, map[string]any{"componentDependencies": []any{
				unresolvedDependency{componentReference: missing, Error: rootErr.Error(), CompRef: []componentReference{missing}},
			}})
		}
		closure = []*descriptor.Descriptor{root}
	}

	components := make([]*v2.Component, 0, len(closure))
	for _, desc := range closure {
		converted, err := toV2(desc)
		if err != nil {
			return answer{}, err
		}
		components = append(components, &converted.Component)
	}
	paths := referencePaths(components)
	dependencies := make([]any, 0, len(components))
	for i, component := range components {
		if populate == populateReferences {
			dependencies = append(dependencies, referencedDependency{componentReference: referenceTo(component), CompRef: paths[i]})
			continue
		}
		dependencies = append(dependencies, populatedDependency{wireComponent: wireComponentOf(component), CompRef: paths[i]})
	}
	return jsonAnswer(http.StatusOK, map[string]any{"componentDependencies": dependencies})
}

func referenceTo(component *v2.Component) componentReference {
	return componentReference{Name: component.Name, Version: component.Version, RepositoryContexts: component.RepositoryContexts}
}

// componentKey identifies a component version.
type componentKey struct{ name, version string }

// referencePaths returns, for every component of a closure whose first entry is the
// root, a shortest path of references from the root to it, both ends included. A
// component nothing references keeps the path that holds only itself.
func referencePaths(components []*v2.Component) [][]componentReference {
	index := make(map[componentKey]int, len(components))
	for i, component := range components {
		index[componentKey{component.Name, component.Version}] = i
	}
	paths := make([][]componentReference, len(components))
	if len(components) == 0 {
		return paths
	}
	paths[0] = []componentReference{referenceTo(components[0])}
	queue := []int{0}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for _, reference := range components[at].References {
			to, known := index[componentKey{reference.Component, reference.Version}]
			if !known || paths[to] != nil {
				continue
			}
			paths[to] = append(slices.Clone(paths[at]), referenceTo(components[to]))
			queue = append(queue, to)
		}
	}
	for i := range paths {
		if paths[i] == nil {
			paths[i] = []componentReference{referenceTo(components[i])}
		}
	}
	return paths
}

// depths returns how many references away from the root every component of a closure
// is, and -1 for one no reference leads to.
func depths(closure []*descriptor.Descriptor) []int {
	index := make(map[componentKey]int, len(closure))
	for i, desc := range closure {
		index[componentKey{desc.Component.Name, desc.Component.Version}] = i
	}
	depth := make([]int, len(closure))
	for i := range depth {
		depth[i] = -1
	}
	if len(closure) == 0 {
		return depth
	}
	depth[0] = 0
	queue := []int{0}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for _, reference := range closure[at].Component.References {
			to, known := index[componentKey{reference.Component, reference.Version}]
			if !known || depth[to] >= 0 {
				continue
			}
			depth[to] = depth[at] + 1
			queue = append(queue, to)
		}
	}
	return depth
}

// componentResponsibles serves GET /ocm/component/responsibles (components.py, class
// ComponentResponsibles). The new model knows no responsibles.
func (a *API) componentResponsibles(*http.Request, *request) (answer, error) {
	return jsonAnswer(http.StatusOK, map[string]any{"responsibles": []any{}, "statuses": []any{}})
}
