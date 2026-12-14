package v1

import "testing"

func TestUnsupportedFeature(t *testing.T) {
	all := Features{Suspend: true, GPU: true, DataStoreMount: true, FileTransfers: true, ImageCache: true, SensitiveEnvironment: true}
	sensitive := AnalysisSpec{SensitiveEnvironment: map[string]string{"API_KEY": "x"}}
	noTransfers := all
	noTransfers.FileTransfers = false
	inputs := []InputSpec{{IRODSPath: "/zone/home/u/in.txt", Type: "fileinput"}}

	tests := []struct {
		name string
		spec AnalysisSpec
		f    Features
		want string
	}{
		{"nothing needed", AnalysisSpec{}, Features{}, ""},
		{"gpu requested and supported", AnalysisSpec{GPU: &GPUSpec{Count: 1}}, all, ""},
		{"gpu requested but unsupported", AnalysisSpec{GPU: &GPUSpec{Count: 1}}, Features{FileTransfers: true}, "gpu"},
		{"mount preferred but unsupported falls back to transfers", AnalysisSpec{MountDataStore: true, Inputs: inputs}, Features{FileTransfers: true}, ""},
		{"inputs with mount requested and supported", AnalysisSpec{MountDataStore: true, Inputs: inputs}, noTransfers, ""},
		{"inputs without mount and no transfers", AnalysisSpec{Inputs: inputs}, noTransfers, "fileTransfers"},
		{"inputs with mount preferred but neither available", AnalysisSpec{MountDataStore: true, Inputs: inputs}, Features{}, "fileTransfers"},
		{"vice on an operator that lists no kinds", AnalysisSpec{Kind: AnalysisKindVICE}, Features{}, ""},
		{"agent on an operator that lists no kinds", AnalysisSpec{Kind: AnalysisKindAgent}, Features{}, "analysis kind agent"},
		{"agent on an agent operator", AnalysisSpec{Kind: AnalysisKindAgent}, Features{AnalysisKinds: []AnalysisKind{AnalysisKindAgent}}, ""},
		{"vice on an agent-only operator", AnalysisSpec{}, Features{AnalysisKinds: []AnalysisKind{AnalysisKindAgent}}, "analysis kind vice"},
		{"sensitive environment supported", sensitive, all, ""},
		{"sensitive environment unsupported", sensitive, Features{FileTransfers: true}, "sensitiveEnvironment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.spec.UnsupportedFeature(tt.f); got != tt.want {
				t.Errorf("UnsupportedFeature() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAnalysisMatches(t *testing.T) {
	a := Analysis{
		AnalysisID: "a1", ExternalID: "e1", Username: "alice", UserID: "u1", AppID: "app1", Subdomain: "a1234",
	}
	tests := []struct {
		name    string
		filters map[string]string
		want    bool
	}{
		{"no filters", nil, true},
		{"one matching filter", map[string]string{FilterUsername: "alice"}, true},
		{"every filter matching", map[string]string{
			FilterAnalysisID: "a1", FilterExternalID: "e1", FilterUsername: "alice",
			FilterUserID: "u1", FilterAppID: "app1", FilterSubdomain: "a1234",
		}, true},
		{"one filter not matching", map[string]string{FilterUsername: "alice", FilterAppID: "other"}, false},
		{"unknown filter never matches", map[string]string{"app-name": "x"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := a.Matches(tt.filters); got != tt.want {
				t.Errorf("Matches(%v) = %v, want %v", tt.filters, got, tt.want)
			}
		})
	}
}

// TestAnalysisMatchesUsernameLabel covers the quota, which filters by a
// username's label value, as vice-operator's listing selects on.
func TestAnalysisMatchesUsernameLabel(t *testing.T) {
	tests := []struct {
		username string
		filter   string
		want     bool
	}{
		{"Jane.Doe", "jane-doe", true},
		{"Jane.Doe", "Jane.Doe", true},
		{"jane.doe", "jane-doe", true},
		{"_jane", "u-xxx-jane", true},
		{"jane.doe", "john-doe", false},
	}
	for _, tt := range tests {
		t.Run(tt.username+"/"+tt.filter, func(t *testing.T) {
			a := Analysis{Username: tt.username}
			if got := a.Matches(map[string]string{FilterUsername: tt.filter}); got != tt.want {
				t.Errorf("Matches(username=%q) = %v, want %v", tt.filter, got, tt.want)
			}
		})
	}
}

func TestAnalysisStatePredicates(t *testing.T) {
	tests := []struct {
		state         AnalysisState
		suspendedLike bool
		terminal      bool
	}{
		{StatePending, false, false},
		{StateStarting, false, false},
		{StateRunning, false, false},
		{StateSuspending, true, false},
		{StateSuspended, true, false},
		{StateResuming, true, false},
		{StateStopping, false, false},
		{StateCompleted, false, true},
		{StateFailed, false, true},
	}
	if len(tests) != len(AnalysisStates) {
		t.Fatalf("table covers %d states, AnalysisStates has %d", len(tests), len(AnalysisStates))
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			if got := tt.state.IsSuspendedLike(); got != tt.suspendedLike {
				t.Errorf("IsSuspendedLike() = %v, want %v", got, tt.suspendedLike)
			}
			if got := tt.state.IsTerminal(); got != tt.terminal {
				t.Errorf("IsTerminal() = %v, want %v", got, tt.terminal)
			}
		})
	}
}

func TestValidateRejectsNegativeIdleTimeout(t *testing.T) {
	spec := AnalysisSpec{
		AnalysisID: "a", ExternalID: "e", JobName: "j", Submitter: "s",
		Container: ContainerSpec{Image: "img", Ports: []int{8888}},
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	spec.Suspend = &SuspendSpec{IdleTimeoutSeconds: -1}
	if err := spec.Validate(); err == nil {
		t.Error("negative idle timeout accepted")
	}
}

func TestInfoSupportsSpecVersion(t *testing.T) {
	info := Info{SpecVersions: []int{1}}
	if !info.SupportsSpecVersion(1) || info.SupportsSpecVersion(2) {
		t.Errorf("SupportsSpecVersion wrong for %v", info.SpecVersions)
	}
}
