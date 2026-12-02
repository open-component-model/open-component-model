package scanpolicy

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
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

// repositoryScheme knows the repository types a Repository object may spell, including
// the legacy names, which the controller accepts and the service does not.
var repositoryScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	ocirepository.MustAddToScheme(scheme)
	ocirepository.MustAddLegacyToScheme(scheme)
	return scheme
}()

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
	repository, err := repositorySpecification(component.RepositorySpec.Raw)
	if err != nil {
		return odgv2.ScanPolicySpec{}, err
	}
	mode, ok := modes[spec.Mode]
	if !ok {
		return odgv2.ScanPolicySpec{}, fmt.Errorf("unknown mode %q", spec.Mode)
	}

	// The names differ: the API's `interval` is how often the policy is expanded, which
	// the custom resource calls resolveInterval, and the custom resource's interval, how
	// often artifacts are scanned again, is the API's `rescan_interval`.
	result := odgv2.ScanPolicySpec{
		Repository:     repository,
		Component:      component.Component,
		Scanners:       slices.Clone(spec.Scanners),
		Mode:           mode,
		Interval:       duration(spec.ResolveInterval),
		RescanInterval: duration(spec.Interval),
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

// repositorySpecification returns the repository specification of a Repository object
// as the service accepts it.
//
// The controller also resolves repositories spelled with a legacy type (OCIRegistry),
// the service only those with a current one. A specification of a type this controller
// knows is therefore written with the canonical type of what it is; one of another type
// (a plugin) is passed on as it is, for the service to accept or refuse.
func repositorySpecification(raw []byte) (jsontext.Value, error) {
	var typed struct {
		Type runtime.Type `json:"type"`
	}
	if err := json.Unmarshal(raw, &typed); err != nil {
		return nil, fmt.Errorf("invalid repository specification: %w", err)
	}
	if typed.Type.IsEmpty() {
		return nil, errors.New("invalid repository specification: it has no type")
	}

	if !repositoryScheme.IsRegistered(typed.Type) {
		value := jsontext.Value(bytes.Clone(raw))
		if err := value.Compact(); err != nil {
			return nil, fmt.Errorf("invalid repository specification: %w", err)
		}
		return value, nil
	}

	repository, err := repositoryScheme.NewObject(typed.Type)
	if err != nil {
		return nil, fmt.Errorf("invalid repository specification: %w", err)
	}
	if err := repositoryScheme.Decode(bytes.NewReader(raw), repository); err != nil {
		return nil, fmt.Errorf("invalid repository specification of type %s: %w", typed.Type, err)
	}
	switch repository.(type) {
	case *oci.Repository:
		repository.SetType(runtime.NewVersionedType(oci.Type, oci.Version))
	case *ctf.Repository:
		repository.SetType(runtime.NewVersionedType(ctf.Type, ctf.Version))
	}
	value, err := json.Marshal(repository, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("invalid repository specification of type %s: %w", typed.Type, err)
	}
	return value, nil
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
