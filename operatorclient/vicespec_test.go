package operatorclient

import (
	"encoding/json"
	"strings"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validVICESpec() VICESpec {
	return VICESpec{
		SpecVersion: CurrentVICESpecVersion,
		AnalysisID:  "analysis-1",
		ExternalID:  "external-1",
		JobName:     "my analysis",
		AppID:       "app-1",
		AppName:     "JupyterLab",
		UserID:      "user-1",
		Submitter:   "someuser",
		UserLoginIP: "10.0.0.1",
		Container: ContainerSpec{
			Image:      "cyverse/jupyter",
			Tag:        "latest",
			UID:        1000,
			Ports:      []int{8888},
			WorkingDir: "/de-app-work",
		},
	}
}

// testDigest is a well-formed image digest for agent specs.
var testDigest = "sha256:" + strings.Repeat("0", 64)

// asAgent makes a spec a valid agent before applying mutate.
func asAgent(mutate func(*VICESpec)) func(*VICESpec) {
	return func(s *VICESpec) {
		s.Kind = opapi.AnalysisKindAgent
		s.Container.Digest = testDigest
		s.Container.WorkingDir = "/home/agent"
		mutate(s)
	}
}

// launchSpec is a valid spec for scheduler tests, with analysis ID "a-1".
func launchSpec() *VICESpec {
	s := validVICESpec()
	s.AnalysisID = "a-1"
	return &s
}

func TestVICESpecValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*VICESpec)
		wantErr string
	}{
		{name: "valid", mutate: func(*VICESpec) {}},
		{name: "missing analysisID", mutate: func(s *VICESpec) { s.AnalysisID = "" }, wantErr: "analysisID is required"},
		{name: "missing externalID", mutate: func(s *VICESpec) { s.ExternalID = "" }, wantErr: "externalID is required"},
		{name: "missing jobName", mutate: func(s *VICESpec) { s.JobName = "" }, wantErr: "jobName is required"},
		{name: "missing submitter", mutate: func(s *VICESpec) { s.Submitter = "" }, wantErr: "submitter is required"},
		{name: "missing image", mutate: func(s *VICESpec) { s.Container.Image = "" }, wantErr: "container image is required"},
		{name: "no ports", mutate: func(s *VICESpec) { s.Container.Ports = nil }, wantErr: "container must expose at least one port"},
		{name: "vice ignores the digest", mutate: func(s *VICESpec) { s.Container.Digest = "not-a-digest" }},
		{name: "unknown kind", mutate: func(s *VICESpec) { s.Kind = "batch" }, wantErr: `unknown analysis kind "batch"`},
		{name: "valid agent", mutate: asAgent(func(*VICESpec) {})},
		{name: "agent without a digest", mutate: asAgent(func(s *VICESpec) { s.Container.Digest = "" }),
			wantErr: `an agent's container.digest must be a sha256 digest, not ""`},
		{name: "agent with a tag for a digest", mutate: asAgent(func(s *VICESpec) { s.Container.Digest = "latest" }),
			wantErr: `an agent's container.digest must be a sha256 digest, not "latest"`},
		{name: "agent without a working directory", mutate: asAgent(func(s *VICESpec) { s.Container.WorkingDir = "" }),
			wantErr: `an agent's container.workingDir must be a clean absolute path other than /, not ""`},
		{name: "agent with a relative working directory", mutate: asAgent(func(s *VICESpec) { s.Container.WorkingDir = "work" }),
			wantErr: `an agent's container.workingDir must be a clean absolute path other than /, not "work"`},
		{name: "agent working in /", mutate: asAgent(func(s *VICESpec) { s.Container.WorkingDir = "/" }),
			wantErr: `an agent's container.workingDir must be a clean absolute path other than /, not "/"`},
		{name: "agent working directory with a trailing slash", mutate: asAgent(func(s *VICESpec) { s.Container.WorkingDir = "/home/agent/" }),
			wantErr: `an agent's container.workingDir must be a clean absolute path other than /, not "/home/agent/"`},
		{name: "agent working directory with ..", mutate: asAgent(func(s *VICESpec) { s.Container.WorkingDir = "/home/agent/../etc" }),
			wantErr: `an agent's container.workingDir must be a clean absolute path other than /, not "/home/agent/../etc"`},
		{name: "agent image that carries a digest", mutate: asAgent(func(s *VICESpec) { s.Container.Image = "cyverse/agent@" + testDigest }),
			wantErr: `an agent's container.image must not carry a digest; put it in container.digest, not "cyverse/agent@` + testDigest + `"`},
		{
			name: "key in both Environment and SensitiveEnvironment",
			mutate: func(s *VICESpec) {
				s.Environment = map[string]string{"FOO": "bar"}
				s.SensitiveEnvironment = map[string]string{"FOO": "shh"}
			},
			wantErr: `environment variable "FOO" set in both Environment and SensitiveEnvironment`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := validVICESpec()
			tt.mutate(&spec)
			err := spec.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

// TestVICESpecRoundTrip guards the wire contract: a spec survives a JSON
// round-trip unchanged, including the nil-vs-set distinction on the optional
// GPU and shared-memory fields.
func TestVICESpecRoundTrip(t *testing.T) {
	shm := int64(1 << 30)
	spec := validVICESpec()
	spec.Environment = map[string]string{"FOO": "bar"}
	spec.Resources = ResourceSpec{
		MinCPUCores:       1,
		MaxCPUCores:       4,
		MinMemoryBytes:    1 << 30,
		MaxMemoryBytes:    8 << 30,
		MinDiskBytes:      16 << 30,
		SharedMemoryBytes: &shm,
	}
	spec.GPU = &GPUSpec{Vendor: GPUVendorNvidia, Count: 1, Models: []string{"NVIDIA-A10G"}}
	spec.Inputs = []InputSpec{{IRODSPath: "/zone/home/user/in.txt", Type: "fileinput"}}
	spec.InputPathListPaths = []string{"/zone/home/user/in.txt"}
	spec.FileMetadata = []MetadataAVU{{Attribute: "ipc-analysis-id", Value: "analysis-1", Unit: ""}}

	data, err := json.Marshal(spec)
	require.NoError(t, err)

	var got VICESpec
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, spec, got)
}

func TestVICESpecRequestedGPU(t *testing.T) {
	tests := []struct {
		name       string
		gpu        *GPUSpec
		wantVendor string
		wantModels []string
	}{
		{name: "no gpu", gpu: nil, wantVendor: "", wantModels: nil},
		{name: "unset vendor defaults to nvidia", gpu: &GPUSpec{Count: 1}, wantVendor: GPUVendorNvidia, wantModels: nil},
		{name: "explicit nvidia", gpu: &GPUSpec{Vendor: GPUVendorNvidia, Count: 1}, wantVendor: GPUVendorNvidia},
		{name: "explicit amd", gpu: &GPUSpec{Vendor: GPUVendorAMD, Count: 2}, wantVendor: GPUVendorAMD},
		{
			name:       "with models",
			gpu:        &GPUSpec{Vendor: GPUVendorNvidia, Count: 1, Models: []string{"NVIDIA-A10G", "NVIDIA-L4"}},
			wantVendor: GPUVendorNvidia,
			wantModels: []string{"NVIDIA-A10G", "NVIDIA-L4"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := validVICESpec()
			spec.GPU = tt.gpu
			assert.Equal(t, tt.wantVendor, spec.RequestedGPUVendor())
			assert.Equal(t, tt.wantModels, spec.RequestedGPUModels())
		})
	}
}

// TestVICESpecGPUOmittedWhenNil confirms GPU and SharedMemoryBytes serialize
// away entirely when unset, so a no-GPU analysis carries no GPU object on the
// wire (the operator reads "absent" as "no GPU requested").
func TestVICESpecGPUOmittedWhenNil(t *testing.T) {
	spec := validVICESpec()
	data, err := json.Marshal(spec)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "\"gpu\"")
	assert.NotContains(t, string(data), "sharedMemoryBytes")
}
