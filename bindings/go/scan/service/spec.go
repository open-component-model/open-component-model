package service

import _ "embed"

// Spec is the OpenAPI document of the scanner contract. [NewHandler] serves it at
// GET /v1/openapi.yaml.
//
//go:embed openapi.yaml
var Spec []byte
