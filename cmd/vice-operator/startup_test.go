package main

import (
	"testing"

	"github.com/cyverse-de/app-exposer/operator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildEgressConfigBlockedCIDRs(t *testing.T) {
	tests := []struct {
		name        string
		in          egressInputs
		wantBlocked []string
		wantErr     bool
	}{
		{
			name:        "private ranges are blocked by default",
			in:          egressInputs{namespace: "vice-apps"},
			wantBlocked: operator.PrivateCIDRs,
		},
		{
			name: "site hosts are added after the private ranges, without repeats",
			in: egressInputs{
				namespace:    "vice-apps",
				blockedCIDRs: []string{"128.196.65.38/32", "10.0.0.0/8"},
			},
			wantBlocked: append(append([]string{}, operator.PrivateCIDRs...), "128.196.65.38/32"),
		},
		{
			name:    "invalid blocked CIDR is rejected",
			in:      egressInputs{namespace: "vice-apps", blockedCIDRs: []string{"not-a-cidr"}},
			wantErr: true,
		},
		{
			name:    "invalid service CIDR is rejected",
			in:      egressInputs{namespace: "vice-apps", serviceCIDR: "10.96.0.0/33"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No Keycloak URL, so nothing is resolved over the network.
			tt.in.disableViceProxyAuth = true
			cfg, err := buildEgressConfig(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBlocked, cfg.BlockedCIDRs)
		})
	}
}

func TestMergeCIDRs(t *testing.T) {
	tests := []struct {
		name  string
		lists [][]string
		want  []string
	}{
		{name: "no lists", want: nil},
		{name: "keeps order", lists: [][]string{{"b/32", "a/32"}, {"c/32"}}, want: []string{"b/32", "a/32", "c/32"}},
		{name: "drops repeats", lists: [][]string{{"a/32", "b/32"}, {"b/32", "a/32", "c/32"}}, want: []string{"a/32", "b/32", "c/32"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, mergeCIDRs(tt.lists...))
		})
	}
}
