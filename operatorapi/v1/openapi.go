package v1

import _ "embed"

// OpenAPI is the v1 contract as an OpenAPI 3 document (openapi.yaml).
//
//go:embed openapi.yaml
var OpenAPI []byte
