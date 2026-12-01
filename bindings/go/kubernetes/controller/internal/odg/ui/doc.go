// Package ui serves the Open Delivery Gear dashboard, the single-page application whose
// sources are in kubernetes/controller/ui, from the api role of the service.
//
// The dashboard is built with "task ui/build" into the directory dist of this package
// and embedded into binaries built with the tag odg_ui. Without the tag the package
// carries no dashboard and says so where it would be served, which keeps the module
// buildable without Node.js.
//
// [New] is the part of the service that mounts two things, neither traced nor logged:
//
//   - GET /dynamic/config.js, the script that tells the dashboard where the API is
//     (server.baseURL of odg.config.ocm.software);
//   - GET /, the dashboard and everything no other route answers.
package ui
