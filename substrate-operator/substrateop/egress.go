package substrateop

import (
	"net/url"
	"strconv"

	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const (
	// egressPolicyName is the only name Substrate accepts for an actor's policy.
	egressPolicyName = "default"
	// brokerJWTSeconds is each broker token's lifetime; the gateway reuses a
	// token while enough of it remains.
	brokerJWTSeconds = 3600
	// BrokerAuthHeader is the header the transfers container sends with a
	// placeholder, which the gateway replaces with the actor's JWT.
	BrokerAuthHeader = "Authorization"
)

// TransfersConfig stages analysis inputs and outputs through the data broker.
type TransfersConfig struct {
	// BrokerURL is where the transfers container reaches the broker, through
	// the egress gateway. Over https the broker's certificate must chain to a
	// public CA, the only roots the gateway trusts.
	BrokerURL *url.URL
	// Image is the vice-transfers image, pinned by digest.
	Image string
}

// egressPolicy approximates VICE's open egress within what Substrate
// allows: cleartext HTTP on port 80 and TLS passed through on 443, to any
// host. With transfers configured, requests to the broker carry the actor's
// JWT; an exact hostname outranks "*", so that rule decides for the broker.
func (o *Operator) egressPolicy(r *store.Record) *ateapi.EgressPolicy {
	rules := []*ateapi.EgressRule{
		{Http: &ateapi.HttpRule{Hostnames: []string{"*"}, Ports: ports(80)}},
		{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: []string{"*"}, Ports: ports(443)}},
	}
	if t := o.cfg.Transfers; t != nil {
		rules = append(rules, brokerRule(t.BrokerURL))
	}
	return &ateapi.EgressPolicy{
		Metadata: &ateapi.ResourceMetadata{Atespace: r.Atespace, Name: egressPolicyName},
		Rules:    rules,
	}
}

func brokerRule(u *url.URL) *ateapi.EgressRule {
	effects := &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
		Header: BrokerAuthHeader,
		Prefix: "Bearer ",
		ActorJwt: &ateapi.ActorJwtSource{
			Audiences:         []string{BrokerAudience(u)},
			ExpirationSeconds: brokerJWTSeconds,
		},
	}}}
	hosts := []string{u.Hostname()}
	if u.Scheme == "https" {
		return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: hosts, Ports: ports(brokerPort(u, 443)), Effects: effects}}
	}
	return &ateapi.EgressRule{Http: &ateapi.HttpRule{Hostnames: hosts, Ports: ports(brokerPort(u, 80)), Effects: effects}}
}

// BrokerAudience is the audience of the actor JWTs the broker accepts.
func BrokerAudience(u *url.URL) string {
	return u.Scheme + "://" + u.Host
}

func brokerPort(u *url.URL, fallback int32) int32 {
	if p, err := strconv.ParseInt(u.Port(), 10, 32); err == nil {
		return int32(p)
	}
	return fallback
}

func ports(n int32) *ateapi.Ports {
	return &ateapi.Ports{Numbers: []int32{n}}
}
