package v1

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/cyverse-de/app-exposer/constants"
)

// Domain ID types, re-exported so callers of this package don't need to import
// constants just to hold an identifier.
type (
	AnalysisID = constants.AnalysisID
	ExternalID = constants.ExternalID
)

// CurrentSpecVersion is the AnalysisSpec wire-contract version that this build
// emits and understands. An operator rejects specs whose SpecVersion it cannot
// build, and the scheduler treats "operator too old for this spec version" as
// "skip this operator", the same way it treats a capacity miss. Bump this
// whenever AnalysisSpec changes in a way an older operator could not
// faithfully build; purely additive optional fields do not need a bump.
const CurrentSpecVersion = 2

// SensitiveEnvMinSpecVersion is the first spec version that carries
// SensitiveEnvironment. Older spec-aware operators would drop the field, and
// the legacy bundle path refuses it, so such specs never fall back to either.
const SensitiveEnvMinSpecVersion = 2

// AnalysisKind says what an analysis is, which decides the operators that can
// run it and the rules its spec must follow.
type AnalysisKind string

const (
	// AnalysisKindVICE is an interactive web app; the kind of a spec that
	// names none.
	AnalysisKindVICE AnalysisKind = "vice"
	// AnalysisKindAgent is an agent, run by substrate-operator. Its image must
	// be pinned by digest and its spec must name the image's WORKDIR.
	AnalysisKindAgent AnalysisKind = "agent"
)

// digestPattern matches an image digest in the form registries report.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Canonical GPU vendor identifiers. These are the vendor-neutral names the
// scheduler matches on and that GPUSpec.Vendor carries; each operator maps them
// onto its own cluster-specific resource names and node-label schemes.
const (
	GPUVendorNvidia = "nvidia"
	GPUVendorAMD    = "amd"
)

// AnalysisSpec is the cluster-agnostic description of a VICE analysis that
// app-exposer sends to an operator. It carries what the analysis is; the
// operator decides how to realize it on its cluster.
//
// The fields are resolved values, not raw model.Job internals: app-exposer
// computes iRODS paths, sorted arguments, output directory, excludes, etc., so
// operators never need a model.Job dependency. The deliberate exception is
// resource asks (see ResourceSpec), which ride raw because clamping to cluster
// limits is a policy each operator owns. The field-by-field mapping is in
// plans/operator-side-bundle-construction-field-audit.md.
type AnalysisSpec struct {
	// SpecVersion identifies the wire-contract version. See CurrentSpecVersion.
	SpecVersion int `json:"specVersion"`

	// Identity. The subdomain is not carried; operators recompute it from
	// UserID + ExternalID via common.Subdomain.
	AnalysisID  AnalysisID `json:"analysisID"`  // job.ID; canonical id, cleanup key
	ExternalID  ExternalID `json:"externalID"`  // job.InvocationID; basis for resource names
	JobName     string     `json:"jobName"`     // job.Name; required, non-empty
	AppID       string     `json:"appID"`       //
	AppName     string     `json:"appName"`     //
	UserID      string     `json:"userID"`      //
	Submitter   string     `json:"submitter"`   // raw username; the operator applies its user suffix
	UserLoginIP string     `json:"userLoginIP"` // resolved via Apps.GetUserIP

	// Container is the interactive analysis container. VICE is single-step by
	// invariant, so this is one container, not a list.
	Container ContainerSpec `json:"container"`

	// Environment for the analysis container (model.Step.Environment).
	Environment map[string]string `json:"environment,omitempty"`

	// SensitiveEnvironment holds environment variables that must never be
	// written anywhere a plain one is, such as the pod spec; vice-operator
	// delivers them through a Secret. Requires Features.SensitiveEnvironment.
	SensitiveEnvironment map[string]string `json:"sensitiveEnvironment,omitempty"`

	// Resources are raw asks; the operator applies its own default/clamp
	// policy. GPU is nil when the analysis requests no GPU.
	Resources ResourceSpec `json:"resources"`
	GPU       *GPUSpec     `json:"gpu,omitempty"`

	// MountDataStore is a preference: mount the Data Store into the analysis
	// when the operator supports it (Features.DataStoreMount), otherwise stage
	// inputs and outputs with file transfers.
	MountDataStore bool `json:"mountDataStore"`
	// UserHome is the resolved iRODS home directory for the user.
	UserHome string `json:"userHome"`
	// OutputDirectory is the resolved model.Job.OutputDirectory() for the job.
	OutputDirectory string `json:"outputDirectory"`
	// ExcludeArguments is the resolved model.Job.ExcludeArguments() for the job.
	ExcludeArguments []string `json:"excludeArguments,omitempty"`
	// Inputs is the full input list.
	Inputs []InputSpec `json:"inputs,omitempty"`
	// InputPathListPaths is the ticketless subset of the input list that file
	// transfers stage into the analysis.
	InputPathListPaths []string `json:"inputPathListPaths,omitempty"`
	// FileMetadata is applied to uploaded output files.
	FileMetadata []MetadataAVU `json:"fileMetadata,omitempty"`

	// Kind is the kind of analysis; empty means AnalysisKindVICE.
	Kind AnalysisKind `json:"kind,omitempty"`

	// Suspend configures automatic suspension. Nil means the operator's
	// default; operators whose Features.Suspend is false ignore it.
	Suspend *SuspendSpec `json:"suspend,omitempty"`

	// AllowHTTPEgress lets the analysis open outbound HTTP and HTTPS
	// connections. Operators that control egress per analysis block it
	// unless this is set; vice-operator's egress follows its network
	// policies and ignores it.
	AllowHTTPEgress bool `json:"allowHTTPEgress,omitempty"`
}

// ContainerSpec describes the interactive analysis container. Arguments is the
// output of model.Step.Arguments() (executable plus sorted parameters), so
// operators never re-derive DE argument semantics.
type ContainerSpec struct {
	Image      string `json:"image"`
	Tag        string `json:"tag"`
	UID        int    `json:"uid"`
	Ports      []int  `json:"ports,omitempty"`
	EntryPoint string `json:"entryPoint,omitempty"`
	// WorkingDir is required for agents, as the image's WORKDIR; for vice,
	// empty means the image's WORKDIR.
	WorkingDir string `json:"workingDir,omitempty"`
	// Digest pins the image, e.g. "sha256:…". Agents require it; vice-operator
	// ignores it.
	Digest    string   `json:"digest,omitempty"`
	Arguments []string `json:"arguments,omitempty"`
}

// ResourceSpec carries the analysis's raw resource asks. Unlike the rest of
// AnalysisSpec these are not pre-clamped: what a cluster grants is cluster
// configuration the operator owns.
type ResourceSpec struct {
	MinCPUCores       float32 `json:"minCPUCores"`                 // request
	MaxCPUCores       float32 `json:"maxCPUCores"`                 // limit
	MinMemoryBytes    int64   `json:"minMemoryBytes"`              // request
	MaxMemoryBytes    int64   `json:"maxMemoryBytes"`              // limit
	MinDiskBytes      int64   `json:"minDiskBytes"`                // sizes the working directory
	SharedMemoryBytes *int64  `json:"sharedMemoryBytes,omitempty"` // /dev/shm size; nil when none
}

// GPUSpec is the canonical GPU request. An empty Vendor is read as nvidia for
// backwards compatibility (see AnalysisSpec.RequestedGPUVendor).
type GPUSpec struct {
	Vendor string   `json:"vendor"`           // GPUVendorNvidia | GPUVendorAMD; empty defaults to nvidia
	Count  int64    `json:"count"`            // resolved from MinGPUs/MaxGPUs
	Models []string `json:"models,omitempty"` // canonical GFD names, e.g. "NVIDIA-A10G"; empty = any
}

// InputSpec is one resolved analysis input. A trailing "/" on IRODSPath denotes
// a collection, which is why no separate multiplicity field is needed.
type InputSpec struct {
	IRODSPath string `json:"irodsPath"`
	Type      string `json:"type"` // fileinput | multifileselector | folderinput
}

// MetadataAVU is an attribute/value/unit metadata triple applied to the
// analysis's output files.
type MetadataAVU struct {
	Attribute string `json:"attribute"`
	Value     string `json:"value"`
	Unit      string `json:"unit"`
}

// SuspendSpec configures automatic suspension of an idle analysis.
type SuspendSpec struct {
	// IdleTimeoutSeconds is how long an analysis may go without user traffic
	// before the operator suspends it. 0 disables idle suspension.
	IdleTimeoutSeconds int `json:"idleTimeoutSeconds"`
}

// Validate checks the spec-shape invariants an operator needs before it can
// build an analysis. SpecVersion compatibility is checked separately by the
// receiver against the versions it supports.
func (s *AnalysisSpec) Validate() error {
	if s.AnalysisID == "" {
		return fmt.Errorf("analysisID is required")
	}
	if s.ExternalID == "" {
		return fmt.Errorf("externalID is required")
	}
	if s.JobName == "" {
		return fmt.Errorf("jobName is required")
	}
	if s.Submitter == "" {
		return fmt.Errorf("submitter is required")
	}
	if s.Container.Image == "" {
		return fmt.Errorf("container image is required")
	}
	// VICE apps are interactive web apps whose readiness check and auth proxy
	// target the first container port, so at least one is required.
	if len(s.Container.Ports) == 0 {
		return fmt.Errorf("container must expose at least one port")
	}
	if s.Suspend != nil && s.Suspend.IdleTimeoutSeconds < 0 {
		return fmt.Errorf("suspend.idleTimeoutSeconds must not be negative")
	}
	for k := range s.SensitiveEnvironment {
		if _, ok := s.Environment[k]; ok {
			return fmt.Errorf("environment variable %q set in both Environment and SensitiveEnvironment", k)
		}
	}
	return s.ValidateKind()
}

// ValidateKind checks only the rules of the spec's kind, which app-exposer
// enforces before choosing an operator; Validate includes them.
func (s *AnalysisSpec) ValidateKind() error {
	switch s.AnalysisKind() {
	case AnalysisKindVICE:
		return nil
	case AnalysisKindAgent:
		return s.validateAgent()
	default:
		return fmt.Errorf("unknown analysis kind %q", s.Kind)
	}
}

// AnalysisKind is the spec's kind, defaulting to AnalysisKindVICE.
func (s *AnalysisSpec) AnalysisKind() AnalysisKind {
	if s.Kind == "" {
		return AnalysisKindVICE
	}
	return s.Kind
}

// validateAgent checks what an agent's operator relies on without reading
// the image: the digest it runs, and its WORKDIR, where its durable working
// directory is mounted. That the directory matches the image is checked when
// the image is integrated.
func (s *AnalysisSpec) validateAgent() error {
	if strings.Contains(s.Container.Image, "@") {
		return fmt.Errorf("an agent's container.image must not carry a digest; put it in container.digest, not %q", s.Container.Image)
	}
	if !IsImageDigest(s.Container.Digest) {
		return fmt.Errorf("an agent's container.digest must be a sha256 digest, not %q", s.Container.Digest)
	}
	if !IsAgentWorkingDir(s.Container.WorkingDir) {
		return fmt.Errorf("an agent's container.workingDir must be a clean absolute path other than /, not %q", s.Container.WorkingDir)
	}
	return nil
}

// IsImageDigest reports whether d is an image digest in the form registries
// report, "sha256:" and 64 hex digits.
func IsImageDigest(d string) bool {
	return digestPattern.MatchString(d)
}

// IsAgentWorkingDir reports whether dir can be an agent's working directory.
// It's a mount path as given, so it must already be clean.
func IsAgentWorkingDir(dir string) bool {
	return path.IsAbs(dir) && dir == path.Clean(dir) && dir != "/"
}

// RequestedGPUVendor returns the canonical GPU vendor the analysis requires, or
// "" when it requests no GPU. An unset GPU.Vendor defaults to nvidia.
func (s *AnalysisSpec) RequestedGPUVendor() string {
	if s.GPU == nil {
		return ""
	}
	if s.GPU.Vendor == "" {
		return GPUVendorNvidia
	}
	return s.GPU.Vendor
}

// RequestedGPUModels returns the canonical GPU model names the analysis
// requires, or nil when it has no model constraint.
func (s *AnalysisSpec) RequestedGPUModels() []string {
	if s.GPU == nil {
		return nil
	}
	return s.GPU.Models
}

// RequiresSpecPath reports whether the analysis must not fall back to a legacy
// AnalysisBundle, which can't deliver SensitiveEnvironment without inlining it
// as plain Env.
func (s *AnalysisSpec) RequiresSpecPath() bool {
	return len(s.SensitiveEnvironment) > 0
}

// UnsupportedKind names the spec's kind when f doesn't run it, or returns "".
// Pass zero Features for an operator that predates /v1/info.
func (s *AnalysisSpec) UnsupportedKind(f Features) string {
	if k := s.AnalysisKind(); !f.SupportsKind(k) {
		return "analysis kind " + string(k)
	}
	return ""
}

// UnsupportedFeature returns the name of the first feature the spec needs that
// f does not provide, or "" when f can run the spec. Operators use it to
// reject a launch with 422, and the scheduler uses it to skip operators.
func (s *AnalysisSpec) UnsupportedFeature(f Features) string {
	if k := s.UnsupportedKind(f); k != "" {
		return k
	}
	if s.GPU != nil && !f.GPU {
		return "gpu"
	}
	if len(s.SensitiveEnvironment) > 0 && !f.SensitiveEnvironment {
		return "sensitiveEnvironment"
	}
	// Without file transfers the only way to reach Data Store inputs is a mount,
	// which must be both requested and supported.
	mounted := s.MountDataStore && f.DataStoreMount
	if len(s.Inputs) > 0 && !f.FileTransfers && !mounted {
		return "fileTransfers"
	}
	return ""
}
