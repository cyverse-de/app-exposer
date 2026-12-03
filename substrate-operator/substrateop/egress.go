package substrateop

import (
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// egressPolicyName is the only name Substrate accepts for an actor's policy.
const egressPolicyName = "default"

// egressPolicy approximates VICE's open egress within what Substrate
// allows: cleartext HTTP on port 80 and TLS passed through on 443, to any
// host.
func egressPolicy(r *store.Record) *ateapi.EgressPolicy {
	return &ateapi.EgressPolicy{
		Metadata: &ateapi.ResourceMetadata{Atespace: r.Atespace, Name: egressPolicyName},
		Rules: []*ateapi.EgressRule{
			{Http: &ateapi.HttpRule{Hostnames: []string{"*"}, Ports: ports(80)}},
			{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: []string{"*"}, Ports: ports(443)}},
		},
	}
}

func ports(n int32) *ateapi.Ports {
	return &ateapi.Ports{Numbers: []int32{n}}
}
