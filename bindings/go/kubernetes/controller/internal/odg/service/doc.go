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
// # Errors
//
// A request that cannot be served fails with an error matching one of
// [ErrInvalidArgument], [ErrPermissionDenied], [ErrNotFound] and [ErrConflict]; its text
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
