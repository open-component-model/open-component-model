// Package server is the process of the Open Delivery Gear service: what every role
// shares, and how the parts of the service are put together into one binary.
//
// # What every process has
//
// [Open] builds the [Environment] of a process from its OCM configuration: the
// odg.config.ocm.software entry, the plugin manager, the one credential graph and the
// database, whose login is resolved from that graph. Every command of the odg binary
// starts from it (migrate, triage-policy, import-legacy).
//
// [Run] is the service. On top of the environment it sets up telemetry, opens the
// listener with /healthz, /ready and /metrics, migrates the schema, makes sure a triage
// policy is in force, starts the scanner registry and then builds and runs the
// components of the roles its configuration names. What it shares with them is the
// [Runtime].
//
// # How a part of the service plugs in
//
// The roles of odg.config.ocm.software (api, scheduler, dispatcher) say what a process
// does; a [Component] is a part of the service that does some of it. A package that
// implements one exports a [Factory]:
//
//	func New(ctx context.Context, rt *server.Runtime) (server.Component, error)
//
// and the odg binary registers it for a role by adding one file to its main package:
//
//	func init() {
//		components = append(components, server.Registration{
//			Role: odgv1alpha1.RoleScheduler, Name: "scheduler", New: scheduler.New,
//		})
//	}
//
// Nothing in this package changes when a component is added. A role may have any number
// of components (the api role is the REST API, authentication, the legacy routes and
// the user interface, each a package of its own), and a process runs all components of
// its roles. A role that is configured but has no component in the binary fails the
// start of the process, naming the role.
//
// A component can do three things, each optional:
//
//   - Mount routes on the listener of the process ([Component.Mount] with a [Router]).
//     Routes are traced and logged per pattern; a middleware a component adds with
//     [Router.Use] guards every route of every component, which is how authentication
//     is put in front of the API without the API knowing it.
//   - Run background work until its context is done ([Component.Run]): the loops of the
//     scheduler, the workers of the dispatcher.
//   - Take part in readiness ([Component.Ready]).
//
// # Order of a request
//
// A request for anything but /healthz, /ready and /metrics passes, in this order: panic
// recovery, CORS (the origin of server.baseURL and server.allowedOrigins, credentials
// allowed), the route of the pattern it matches, tracing, the request log, the
// middlewares in the order they were added, the handler. Tracing and the log come after
// the route is known because span and log carry its pattern; a request that matches no
// route is answered by the router (404, 405) and is neither traced nor logged.
package server
