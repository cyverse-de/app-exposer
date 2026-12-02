// Package v1 defines version 1 of the operator API: the HTTP contract between
// app-exposer and the per-cluster operators (vice-operator, substrate-operator)
// that run VICE analyses. openapi.yaml in this directory is the authoritative
// description of the routes; this package holds the shared Go types and route
// constants so clients and servers cannot drift apart.
//
// The contract is deliberately free of Kubernetes types. An operator reports
// analyses as Analysis values with a neutral State, and advertises what it can
// do through Info.Features so app-exposer can route work to an operator that
// supports it.
package v1

// APIVersion is the version string reported in Info.APIVersion.
const APIVersion = "v1"

// PathPrefix is the URL path prefix under which every v1 route is served.
const PathPrefix = "/v1"

// OperatorKind identifies the implementation behind an operator. It is
// informational: scheduling decisions must use Features, not the kind.
type OperatorKind string

const (
	OperatorKindVICE      OperatorKind = "vice"
	OperatorKindSubstrate OperatorKind = "substrate"
)
