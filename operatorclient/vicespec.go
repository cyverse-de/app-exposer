package operatorclient

import opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"

// Aliases for the spec types, whose canonical definitions live in
// operatorapi/v1. They keep pre-v1 call sites compiling until the legacy
// AnalysisBundle path is removed.
type (
	VICESpec      = opapi.AnalysisSpec
	ContainerSpec = opapi.ContainerSpec
	ResourceSpec  = opapi.ResourceSpec
	GPUSpec       = opapi.GPUSpec
	InputSpec     = opapi.InputSpec
	MetadataAVU   = opapi.MetadataAVU
)

// CurrentVICESpecVersion is an alias for opapi.CurrentSpecVersion.
const CurrentVICESpecVersion = opapi.CurrentSpecVersion

// SensitiveEnvMinSpecVersion is an alias for opapi.SensitiveEnvMinSpecVersion.
const SensitiveEnvMinSpecVersion = opapi.SensitiveEnvMinSpecVersion
