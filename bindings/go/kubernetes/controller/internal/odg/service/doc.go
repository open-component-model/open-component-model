// Package service holds the domain services of Open Delivery Gear: what a client may ask
// the service to read or do, whichever HTTP surface the request arrives on. The API of
// /api/v2 and the legacy routes are both thin layers over the services of this package.
//
// # Principals
//
// Every method takes the principal of the request ([auth.Principal]) and enforces what
// the contract of /api/v2 says about roles and tenants:
//
//   - A method names the roles that permit it. A principal that holds none of them is
//     refused ([ErrPermissionDenied]).
//   - Only the bindings of those roles count: their tenant patterns decide what the
//     principal sees. What it does not see is treated as if it did not exist: a list
//     leaves it out, a single object is [ErrNotFound].
//   - A write to an object the principal sees only through a role that does not permit
//     the write, or that names a tenant none of the permitting bindings covers, is
//     [ErrPermissionDenied].
//
// # Tenants
//
// A usage (a resource of a component version) belongs to one tenant; the same resource
// that two tenants select is two usages with assessments of their own. What belongs to
// an artifact (findings, SBOMs, scans, tasks) is shared by every tenant with a usage of
// it. From that follow the rules the services enforce:
//
//   - A selector ([Selector]) may name its tenant. Where one usage is needed and the
//     same coordinates exist in several visible tenants, the request is refused with
//     an error that names the tenants.
//   - A write to what is shared needs the whole audience: changing, retrying or
//     deleting a task needs a writing role that covers every tenant with a usage of
//     the artifact; pushing a report needs a role that covers every tenant. Asking for
//     a scan needs the usage alone.
//   - A rescoring is written by who may write its tenant. One of the empty tenant
//     applies to every tenant and is read by everybody who holds a reading role.
//   - The id, the tenant and the origin of a scan policy are tied
//     ([ValidatePolicyIdentity]), and a tenant puts policies only for repositories its
//     registry allow-list permits. A refusal for the allow-list is
//     [ErrRepositoryNotAllowed] and not [ErrPermissionDenied]: it is about the
//     repository, whoever asks, and it comes after the check of who asks.
//
// # Errors
//
// A request that cannot be served fails with an error matching one of
// [ErrInvalidArgument], [ErrPermissionDenied], [ErrNotFound], [ErrConflict] and
// [ErrRepositoryNotAllowed]; its text
// is for the caller. Every other error is a failure of the service and not for the
// caller to read.
//
// # What is not here
//
// The services hold no SQL (that is the store) and no triage rule (that is the triage
// library): they check requests, decide visibility, call the store and compose the
// functions of triage. A change of the history is one event, written in the transaction
// of the change, by the store where it writes the change itself and by the service
// otherwise.
package service
