package scanpolicy

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// The attributes of a resource identity beside those of the extra identity.
const (
	identityName    = "name"
	identityVersion = "version"
)

// modes maps the scan modes of the custom resource to those of the service.
var modes = map[v1alpha1.ScanMode]odgv2.ScanMode{
	// Without a mode the default of the custom resource applies, also for an object
	// that was stored without it.
	"":                                      odgv2.ScanModeBinary,
	v1alpha1.ScanModeBinary:                 odgv2.ScanModeBinary,
	v1alpha1.ScanModeSBOM:                   odgv2.ScanModeSbom,
	v1alpha1.ScanModeSBOMWithBinaryFallback: odgv2.ScanModeSbomWithBinaryFallback,
}

// PolicyID returns the id of the scan policy that mirrors the ScanPolicy object with the
// given namespace and name of the cluster with the given id.
func PolicyID(clusterID, namespace, name string) string {
	return clusterID + "." + namespace + "." + name
}

// Tenant returns the tenant of the scan policies that mirror the ScanPolicy objects of a
// namespace of the cluster with the given id. Who may read a namespace in the cluster
// and who may read its tenant in the service are thereby the same question.
func Tenant(clusterID, namespace string) string {
	return clusterID + "/" + namespace
}

// specForComponent returns what the service scans for a ScanPolicy that references a
// Component: the selected versions and resources of the component, resolved from the
// repository the Component was resolved from.
func specForComponent(spec *v1alpha1.ScanPolicySpec, component *v1alpha1.ComponentInfo) (odgv2.ScanPolicySpec, error) {
	result, err := commonSpec(spec, component)
	if err != nil {
		return odgv2.ScanPolicySpec{}, err
	}

	if v := spec.Versions; v != nil {
		result.Versions.Constraint = v.Constraint
		if v.Latest > 0 {
			result.Versions.Latest = new(int(v.Latest))
		}
		if v.ReleasedAfter != nil {
			result.Versions.ReleasedAfter = new(v.ReleasedAfter.UTC())
		}
	}
	// Without a selection of its own the policy follows the Component: it covers the
	// version the Component resolved to, which need not be the newest of the repository.
	if result.Versions.Constraint == "" && result.Versions.Latest == nil {
		result.Versions.Exact = []string{component.Version}
	}

	if r := spec.Resources; r != nil {
		result.Resources.Types = slices.Clone(r.Types)
		result.Resources.Names = slices.Clone(r.Names)
	}

	recursive := spec.Recursive == nil || *spec.Recursive
	result.Recursive = &recursive
	return result, nil
}

// specForResource returns what the service scans for a ScanPolicy that references a
// Resource: exactly that resource, in the component version it was found in.
func specForResource(spec *v1alpha1.ScanPolicySpec, component *v1alpha1.ComponentInfo, resource *v1alpha1.ResourceInfo) (odgv2.ScanPolicySpec, error) {
	result, err := commonSpec(spec, component)
	if err != nil {
		return odgv2.ScanPolicySpec{}, err
	}
	if resource == nil || resource.Name == "" {
		return odgv2.ScanPolicySpec{}, errors.New("the status of the resource names no resource")
	}

	identity := maps.Clone(resource.ExtraIdentity)
	if identity == nil {
		identity = make(map[string]string, 2)
	}
	identity[identityName] = resource.Name
	if resource.Version != "" {
		identity[identityVersion] = resource.Version
	}

	result.Versions.Exact = []string{component.Version}
	result.Resources.Identities = []map[string]string{identity}
	result.Recursive = new(false)
	return result, nil
}

// commonSpec returns the part of the spec that does not depend on what is referenced.
func commonSpec(spec *v1alpha1.ScanPolicySpec, component *v1alpha1.ComponentInfo) (odgv2.ScanPolicySpec, error) {
	if component == nil || component.Component == "" || component.Version == "" {
		return odgv2.ScanPolicySpec{}, errors.New("the status names no component version")
	}
	if component.RepositorySpec == nil {
		return odgv2.ScanPolicySpec{}, errors.New("the status names no repository")
	}
	// The specification goes to the service as the Repository object spells it: which
	// types of repository there are, and under which names, is for the service to say.
	// It stores the specification under the canonical name of its type and refuses one
	// it cannot read (400), which shows on the object as the stalled state.
	repository := jsontext.Value(bytes.Clone(component.RepositorySpec.Raw))
	if err := repository.Compact(); err != nil {
		return odgv2.ScanPolicySpec{}, fmt.Errorf("invalid repository specification: %w", err)
	}
	mode, ok := modes[spec.Mode]
	if !ok {
		return odgv2.ScanPolicySpec{}, fmt.Errorf("unknown mode %q", spec.Mode)
	}

	// The names are those of the API: interval is how often the policy is expanded,
	// rescanInterval how often artifacts are scanned again.
	result := odgv2.ScanPolicySpec{
		Repository:     repository,
		Component:      component.Component,
		Scanners:       slices.Clone(spec.Scanners),
		Mode:           mode,
		Interval:       duration(spec.Interval),
		RescanInterval: duration(spec.RescanInterval),
	}
	// Absent means false: the flag is only written when it is set, so that the spec of
	// a policy has one form.
	if spec.Suspend {
		result.Suspend = new(true)
	}
	return result, nil
}

// duration returns a duration as the service reads it, and nothing for none: an
// interval of zero is the default of the service.
func duration(d *metav1.Duration) odgv2.Duration {
	if d == nil || d.Duration == 0 {
		return ""
	}
	return d.Duration.String()
}

// sameSpec reports whether the spec the service stores for a policy says what the spec
// the controller would put says, so that putting it would change nothing.
//
// A member that is absent equals its default, a duration equals the same duration
// spelled otherwise, and a repository specification equals the same specification with
// its members in another order. Everything else is compared as it is written, lists in
// their order: where the two differ only in a way the service would not count as a
// change, the answer is "not the same" and the policy is put, which costs a request and
// changes nothing.
func sameSpec(desired, stored *odgv2.ScanPolicySpec) bool {
	return desired.Component == stored.Component &&
		sameRepository(desired.Repository, stored.Repository) &&
		desired.Versions.Constraint == stored.Versions.Constraint &&
		slices.Equal(desired.Versions.Exact, stored.Versions.Exact) &&
		valueOr(desired.Versions.Latest, 0) == valueOr(stored.Versions.Latest, 0) &&
		valueOr(desired.Versions.ReleasedAfter, time.Time{}).Equal(valueOr(stored.Versions.ReleasedAfter, time.Time{})) &&
		slices.Equal(desired.Resources.Types, stored.Resources.Types) &&
		slices.Equal(desired.Resources.Names, stored.Resources.Names) &&
		slices.EqualFunc(desired.Resources.Identities, stored.Resources.Identities, maps.Equal) &&
		valueOr(desired.Recursive, true) == valueOr(stored.Recursive, true) &&
		slices.Equal(desired.Scanners, stored.Scanners) &&
		cmp.Or(desired.Mode, odgv2.ScanModeBinary) == cmp.Or(stored.Mode, odgv2.ScanModeBinary) &&
		sameDuration(desired.Interval, stored.Interval) &&
		sameDuration(desired.RescanInterval, stored.RescanInterval) &&
		valueOr(desired.Suspend, false) == valueOr(stored.Suspend, false)
}

// valueOr returns what an optional member holds, or its default when it is absent.
func valueOr[T any](value *T, absent T) T {
	if value == nil {
		return absent
	}
	return *value
}

// sameDuration compares two durations of the contract. An absent one is the default of
// the service and equals only an absent one.
func sameDuration(a, b odgv2.Duration) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	first, err := time.ParseDuration(a)
	if err != nil {
		return false
	}
	second, err := time.ParseDuration(b)
	return err == nil && first == second
}

// sameRepository compares two repository specifications as JSON: the same members with
// the same values, in whatever order and spelling.
//
// The service stores a specification under the canonical name of its type, so what it
// returns for a specification that was put with another name of the type (OCIRegistry)
// is not the same JSON. The controller does not know the names: it learns from the
// answer to a put what the service made of what it sent (repositoryForms).
func sameRepository(a, b jsontext.Value) bool {
	first, ok := canonicalJSON(a)
	if !ok {
		return false
	}
	second, ok := canonicalJSON(b)
	return ok && bytes.Equal(first, second)
}

// canonicalJSON returns a JSON value in its canonical form (RFC 8785), and whether it
// is one.
func canonicalJSON(raw jsontext.Value) (jsontext.Value, bool) {
	value := jsontext.Value(bytes.Clone(raw))
	return value, value.Canonicalize() == nil
}

// repositoryForms remembers, per scan policy, the repository specification the
// controller put last and the form the service stored it in, both as canonical JSON.
//
// With it a policy the poller lists is recognised as what the object wants although
// the service spells the repository otherwise than the Repository object does, and is
// not put again. Nothing is remembered across a start of the controller: the first
// reconciliation of such a policy then puts it once, which changes nothing in the
// service and tells the controller the form again.
type repositoryForms struct {
	mu   sync.Mutex
	byID map[string]repositoryForm
}

type repositoryForm struct {
	sent, stored jsontext.Value
}

// remember records what the service stored for what was sent.
func (f *repositoryForms) remember(id string, sent, stored jsontext.Value) {
	sent, ok := canonicalJSON(sent)
	if !ok {
		return
	}
	stored, ok = canonicalJSON(stored)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byID == nil {
		f.byID = make(map[string]repositoryForm)
	}
	f.byID[id] = repositoryForm{sent: sent, stored: stored}
}

// asStored returns the specification the service is known to store for the one the
// controller would send, and the specification itself when that is not known.
func (f *repositoryForms) asStored(id string, send jsontext.Value) jsontext.Value {
	canonical, ok := canonicalJSON(send)
	if !ok {
		return send
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if form, known := f.byID[id]; known && bytes.Equal(form.sent, canonical) {
		return form.stored
	}
	return send
}

// forget drops what is remembered of a policy.
func (f *repositoryForms) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byID, id)
}

// timeOf returns a time of the service as a status holds it. A status keeps whole
// seconds: without cutting the rest off, every time read from the service would differ
// from the one read back from the cluster, and every reconciliation would write.
func timeOf(t *time.Time) *metav1.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	return new(metav1.NewTime(t.UTC().Truncate(time.Second)))
}
