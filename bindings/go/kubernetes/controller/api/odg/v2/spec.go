package odgv2

import _ "embed"

// Spec is the OpenAPI document of the Open Delivery Gear API, /api/v2: the contract
// between the service and its clients. The service serves it at GET
// /api/v2/openapi.yaml.
//
// Everything else in this package is generated from it with oapi-codegen (task
// generate): the models, the [ServerInterface] the service implements and mounts with
// [HandlerWithOptions], and the client ([ClientWithResponses]) the OCM controller and
// the aggregated API server use. Schemas of the scanner contract (a resource, a scan
// report) are not repeated: the document refers to
// bindings/go/scan/service/openapi.yaml and the generated code to its package.
//
// What the generated code does not do is the job of whoever uses it:
//
//   - Nothing is validated. Required members, enum values (every enum has a Valid
//     method), ranges and the defaults the document names are checked and applied by
//     the handlers. A query parameter that is absent is nil, also when the document
//     gives it a default.
//   - Request bodies are decoded by the handlers, with unknown members rejected.
//   - A required array or object of an answer must be set to a non-nil value before it
//     is marshalled; a nil one is written as null, which the document rules out.
//   - Members that hold JSON the service passes on as it is (the data of a finding, the
//     repository of a scan policy, the subject of a rescoring) are jsontext.Value. A
//     required one must hold a JSON object, "{}" when there is nothing to say.
//
// The document says for every operation which roles permit it (x-odg-roles) and how
// tenancy filters it; its description holds the rules that apply to all of them.
//
//go:embed openapi.yaml
var Spec []byte
