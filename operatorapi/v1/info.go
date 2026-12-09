package v1

import "slices"

// Info is the response body of GET /v1/info. Clients call it once per operator
// to learn which contract version and features it supports.
type Info struct {
	APIVersion   string       `json:"apiVersion"`
	OperatorKind OperatorKind `json:"operatorKind"`
	// SpecVersions lists every AnalysisSpec version the operator can build.
	SpecVersions []int `json:"specVersions"`
	// BaseURL is the base URL analysis subdomains are served under.
	BaseURL     string   `json:"baseURL"`
	ClusterName string   `json:"clusterName"`
	Features    Features `json:"features"`
}

// SupportsSpecVersion reports whether the operator can build AnalysisSpec
// version v.
func (i *Info) SupportsSpecVersion(v int) bool {
	return slices.Contains(i.SpecVersions, v)
}

// Features describes optional capabilities. A false feature means the
// corresponding routes return 501 and specs that need it are rejected with 422.
type Features struct {
	// Suspend: POST .../suspend and .../resume work, and idle suspension is
	// honored.
	Suspend bool `json:"suspend"`
	// ResumeHold: PUT .../resume-hold keeps user traffic from resuming a
	// suspended analysis until the next POST .../resume.
	ResumeHold bool `json:"resumeHold,omitempty"`
	// GPU: analyses may request GPUs. See Capacity for vendor and models.
	GPU bool `json:"gpu"`
	// DataStoreMount: the Data Store can be mounted into analyses.
	DataStoreMount bool `json:"dataStoreMount"`
	// FileTransfers: inputs and outputs can be staged with file transfers
	// (download-input-files, save-output-files, save-and-exit uploads).
	FileTransfers bool `json:"fileTransfers"`
	// ImageCache: the /v1/image-cache routes work.
	ImageCache bool `json:"imageCache"`
	// SensitiveEnvironment: AnalysisSpec.SensitiveEnvironment is delivered
	// without being written anywhere plain environment variables are.
	SensitiveEnvironment bool `json:"sensitiveEnvironment"`
	// AnalysisKinds lists the kinds of analysis the operator runs; empty
	// means vice only, as for operators that predate the field.
	AnalysisKinds []AnalysisKind `json:"analysisKinds,omitempty"`
}

// SupportsKind reports whether the operator runs analyses of kind k.
func (f Features) SupportsKind(k AnalysisKind) bool {
	if len(f.AnalysisKinds) == 0 {
		return k == AnalysisKindVICE
	}
	return slices.Contains(f.AnalysisKinds, k)
}

// Capacity is the response body of GET /v1/capacity. AvailableSlots is
// three-valued: positive means "has capacity", 0 means "at capacity", and -1
// means "unlimited". Use HasCapacity rather than comparing directly.
type Capacity struct {
	MaxAnalyses int `json:"maxAnalyses"`
	// RunningAnalyses counts analyses that currently consume compute;
	// suspended analyses are excluded.
	RunningAnalyses    int      `json:"runningAnalyses"`
	AvailableSlots     int      `json:"availableSlots"`
	AllocatableCPU     int64    `json:"allocatableCPU"`    // millicores
	AllocatableMemory  int64    `json:"allocatableMemory"` // bytes
	UsedCPU            int64    `json:"usedCPU"`           // millicores
	UsedMemory         int64    `json:"usedMemory"`        // bytes
	GPUVendor          string   `json:"gpuVendor,omitempty"`
	SupportedGPUModels []string `json:"supportedGPUModels,omitempty"`
	// SpecVersion is the highest AnalysisSpec version the operator can build.
	// Deprecated: kept for unversioned clients; v1 clients use
	// Info.SpecVersions.
	SpecVersion int `json:"specVersion,omitempty"`
}

// HasCapacity reports whether the operator can accept a new analysis.
func (c *Capacity) HasCapacity() bool {
	return c.AvailableSlots != 0
}

// SupportsSpecVersion reports whether the operator can build AnalysisSpec
// version v, according to the deprecated SpecVersion field.
func (c *Capacity) SupportsSpecVersion(v int) bool {
	return c.SpecVersion >= v
}
