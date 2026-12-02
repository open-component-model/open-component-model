// Package odgapiserver is the aggregated API server of Open Delivery Gear: it serves the
// API group scan.delivery.ocm.software to the kube-apiserver, and through it to kubectl,
// straight from the /api/v2 contract of the service.
//
// It is one more client of the service, like the controller that mirrors ScanPolicy
// objects. It stores nothing (there is no etcd), writes nothing and offers no watch: a
// get or a list of a Kubernetes client becomes one or two requests to the service, and
// discovery advertises exactly the verbs get and list.
//
// # Who may read what
//
// The kube-apiserver authenticates the user and forwards the request with the identity
// in request headers; this server checks the front-proxy certificate and asks the
// kube-apiserver whether the user may do what it asks for (a SubjectAccessReview). So
// Kubernetes RBAC decides:
//
//   - resourcereports in namespace N are the reports of the scan policies of the tenant
//     "<cluster id>/N" of the service. Who may list them in N reads the findings of
//     everything the scan policies of N select.
//   - scantasks, scanners and operations are cluster-scoped and show the service as a
//     whole, as far as the identity of this server sees it. They are for those who
//     operate the service.
//
// To the service this server presents its own identity, never the user's: the service
// does not know the users of the cluster. That identity needs a reading role for the
// tenants of the cluster ("<cluster id>/.*"), and for operations to be visible a
// reading role for the empty tenant as well.
//
// # What comes from where
//
//	kind            name                          get                              list
//	ResourceReport  <ScanPolicy name>.<id>        getResourceReport, queryFindings listResourceReports
//	ScanTask        <task id>                     getScanTask                      listScanTasks
//	Scanner         <scanner name>                (the entry of the list)          listScanners
//	Operation       <operation id>                getOperation                     listOperations
//
// The reports of one namespace are listed by tenant; a list across all namespaces asks
// for the policies mirrored from this cluster (origin_cluster). In both cases a report
// is shown only when its tenant is one of this cluster, "<cluster id>/<namespace>", and
// the namespace of the object is taken from that tenant. The rules that tie a policy id
// and a tenant to a cluster, a namespace and a name are those of the contract (package
// odgv2: PolicyID, Tenant, NamespaceOfTenant, PolicyName).
//
// Two clusters that are configured with the same cluster id by mistake would read each
// other's reports. The controller of a cluster puts the UID of its kube-system
// namespace with the origin of the policies it mirrors (origin.cluster_uid). This
// server reads that UID once, when it starts, and never shows a report of a policy
// whose origin carries another one; a policy whose origin carries none is shown. The
// service account of the server therefore needs "get" on the namespace kube-system,
// and the server does not start without it.
//
// A report of a resource that is not linked to its artifact, because the service may
// not read where its content is for the tenant of the namespace, says why in
// status.linkError. The table shows such a resource with the worst severity "NotLinked"
// instead of "CLEAN", and the reason in the wide output (column REASON, which holds the
// error of the first failed task for a resource that is linked).
//
// limit and continue of a list are the page size and the page token of the service (a
// page holds at most [MaxPageSize] entries). An equality or set requirement of a label
// selector on one of the labels the objects carry becomes a filter of the request to
// the service; the selector as a whole, and a field selector on metadata.name and
// metadata.namespace, are applied to every page again, so a page can hold fewer entries
// than asked for without being the last.
//
// # When the service does not answer as expected
//
//	service                         answer to the Kubernetes client
//	404 on a get                    404 NotFound of the resource asked for
//	400                             400 BadRequest with the message of the service
//	422                             400 BadRequest with the code and the message of the service
//	429                             429 TooManyRequests with the Retry-After of the service
//	5xx                             503 ServiceUnavailable
//	no answer                       503 ServiceUnavailable
//	no answer within the bound      504 Timeout
//	401, 403                        500 InternalError: the identity of this server is not accepted
//	anything else                   500 InternalError
//
// The package imports the Kubernetes API server library, which is why it lives outside
// internal/odg: the service and its scanners link no Kubernetes package.
package odgapiserver
