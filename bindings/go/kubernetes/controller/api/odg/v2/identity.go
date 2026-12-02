package odgv2

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The rules that tie the id of a scan policy to its tenant and to the custom resource
// it mirrors live here, beside the contract that states them, and nowhere else: the
// service checks a put with [ValidatePolicyIdentity], the OCM controller names the
// policy of a ScanPolicy object with [PolicyID] and [Tenant], and the aggregated API
// server reads the namespace and the name back with [NamespaceOfTenant] and
// [PolicyName].

// dnsLabel is a DNS label: lower-case letters, digits and '-', at most 63 characters,
// beginning and ending with a letter or digit.
const dnsLabel = `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?`

// MaxClusterUID is the longest cluster uid an origin carries.
const MaxClusterUID = 63

var (
	policyIDForm  = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,251}[a-z0-9])?$`)
	labelForm     = regexp.MustCompile(`^` + dnsLabel + `$`)
	subdomainForm = regexp.MustCompile(`^` + dnsLabel + `(\.` + dnsLabel + `)*$`)
	tenantForm    = regexp.MustCompile(`^(` + dnsLabel + `(/` + dnsLabel + `)?)?$`)
)

// ValidLabel reports whether s is one DNS label: lower-case letters, digits and '-', at
// most 63 characters, beginning and ending with a letter or digit. A cluster id, a
// namespace and each part of a tenant are labels.
func ValidLabel(s string) bool {
	return labelForm.MatchString(s)
}

// ValidPolicyID reports whether id has the form of the id of a scan policy: lower-case
// letters, digits, '.', '_' and '-', beginning and ending with a letter or digit, at
// most 253 characters. A policy that is put has an id of one of the narrower forms of
// [ValidatePolicyIdentity].
func ValidPolicyID(id string) bool {
	return policyIDForm.MatchString(id)
}

// ValidTenant reports whether tenant has the form of the tenant of a scan policy:
// empty, one DNS label, or two DNS labels joined by '/'.
func ValidTenant(tenant string) bool {
	return tenantForm.MatchString(tenant)
}

// PolicyID returns the id of the scan policy that mirrors the ScanPolicy object with
// the given namespace and name of the cluster with the given id:
// "<clusterID>.<namespace>.<name>". Nothing is validated; [ValidatePolicyIdentity] says
// whether the service accepts it.
func PolicyID(clusterID, namespace, name string) string {
	return clusterID + "." + namespace + "." + name
}

// Tenant returns the tenant of the scan policies that mirror the ScanPolicy objects of
// a namespace of the cluster with the given id: "<clusterID>/<namespace>". Who may read
// a namespace in the cluster and who may read its tenant in the service are thereby the
// same question.
func Tenant(clusterID, namespace string) string {
	return clusterID + "/" + namespace
}

// SplitTenant returns the two parts of a tenant of the form "<cluster id>/<namespace>".
// ok is false for every other tenant: the empty one, one of a single label, and what is
// no tenant at all.
func SplitTenant(tenant string) (clusterID, namespace string, ok bool) {
	clusterID, namespace, found := strings.Cut(tenant, "/")
	if !found || !ValidLabel(clusterID) || !ValidLabel(namespace) {
		return "", "", false
	}
	return clusterID, namespace, true
}

// NamespaceOfTenant returns the namespace whose ScanPolicy objects a tenant holds in
// the cluster with the given id; it is the inverse of [Tenant]. ok is false for a
// tenant of another cluster and for one that is not of a namespace.
func NamespaceOfTenant(clusterID, tenant string) (namespace string, ok bool) {
	cluster, namespace, ok := SplitTenant(tenant)
	if !ok || cluster != clusterID {
		return "", false
	}
	return namespace, true
}

// PolicyName returns the name of the ScanPolicy object a scan policy with the given id
// mirrors in a namespace of a cluster; it is the inverse of [PolicyID]. ok is false
// when the id is not one of that namespace, or the rest of it is not the name of an
// object (a DNS subdomain).
func PolicyName(clusterID, namespace, id string) (name string, ok bool) {
	name, ok = strings.CutPrefix(id, PolicyID(clusterID, namespace, ""))
	if !ok || !subdomainForm.MatchString(name) || !ValidPolicyID(id) {
		return "", false
	}
	return name, true
}

// ValidatePolicyIdentity checks that the id, the tenant and the origin of a scan policy
// belong together. There are three forms, and with them an id belongs to one tenant:
//
//   - with an origin (cluster, namespace and name all given; cluster and namespace DNS
//     labels, name a DNS subdomain): the tenant is "<cluster>/<namespace>" and the id
//     "<cluster>.<namespace>.<name>";
//   - without an origin, a tenant other than the empty one: the id is the tenant with
//     '/' written as '.', followed by '.' and one DNS label;
//   - without an origin, the empty tenant: the id is one DNS label.
//
// A cluster uid is given only with an origin. The error says which rule is broken, in
// words a client of the API can be answered with.
func ValidatePolicyIdentity(id, tenant string, origin Origin) error {
	if !ValidPolicyID(id) {
		return fmt.Errorf("%q is not the id of a scan policy: lower-case letters, digits, '.' and '-', "+
			"starting and ending with a letter or digit, at most 253 characters", id)
	}
	if !ValidTenant(tenant) {
		return fmt.Errorf("%q is not the tenant of a scan policy: it is empty, one DNS label (lower-case letters, digits and '-', "+
			"at most 63 characters), or two of them joined by '/'", tenant)
	}
	if origin.Cluster == "" && origin.Namespace == "" && origin.Name == "" {
		if origin.ClusterUID != "" {
			return errors.New("origin.cluster_uid is given without an origin: cluster, namespace and name are given together")
		}
		if tenant == "" {
			if !ValidLabel(id) {
				return fmt.Errorf("a scan policy of the empty tenant has an id that is one DNS label (lower-case letters, digits "+
					"and '-', at most 63 characters, no '.'); %q is not", id)
			}
			return nil
		}
		prefix := strings.ReplaceAll(tenant, "/", ".") + "."
		if name, ok := strings.CutPrefix(id, prefix); !ok || !ValidLabel(name) {
			return fmt.Errorf("a scan policy of tenant %q without origin has an id that is %q followed by one DNS label "+
				"(lower-case letters, digits and '-', at most 63 characters, no '.'); %q is not", tenant, prefix, id)
		}
		return nil
	}
	switch {
	case origin.Cluster == "" || origin.Namespace == "" || origin.Name == "":
		return errors.New("origin is complete or absent: cluster, namespace and name are given together")
	case !ValidLabel(origin.Cluster):
		return fmt.Errorf("origin.cluster %q is not a DNS label", origin.Cluster)
	case !ValidLabel(origin.Namespace):
		return fmt.Errorf("origin.namespace %q is not a DNS label", origin.Namespace)
	case !subdomainForm.MatchString(origin.Name):
		return fmt.Errorf("origin.name %q is not a DNS subdomain", origin.Name)
	case len(origin.ClusterUID) > MaxClusterUID:
		return fmt.Errorf("origin.cluster_uid is longer than %d characters", MaxClusterUID)
	}
	if wanted := Tenant(origin.Cluster, origin.Namespace); tenant != wanted {
		return fmt.Errorf("a scan policy with an origin has the tenant <cluster>/<namespace>: %q, not %q", wanted, tenant)
	}
	if wanted := PolicyID(origin.Cluster, origin.Namespace, origin.Name); id != wanted {
		return fmt.Errorf("a scan policy with an origin has the id <cluster>.<namespace>.<name>: %q, not %q", wanted, id)
	}
	return nil
}
