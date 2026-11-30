// Package service is the HTTP form of the scanner contract.
//
// The contract is the OpenAPI document openapi.yaml ([Spec]); the code generated from it
// is the package v1 (servicev1). This package holds what is written by hand around it:
//
//   - [NewHandler] serves a synchronous [scan.Scanner] over the contract. It is what a
//     scanner binary mounts.
//   - [Client] speaks the contract to a scanner service: it streams a [scan.Request] as
//     one multipart upload and returns the report, or the id of an accepted scan.
//   - [NewRemote] turns a Client back into a blocking [scan.Scanner] for callers without
//     a queue.
//
// A scanner written in another language implements openapi.yaml and needs nothing of
// this package.
package service
