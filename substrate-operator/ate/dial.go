// Package ate connects substrate-operator to the Agent Substrate control API.
// The operator uses the generated ateapi.ControlClient directly; this package
// builds the authenticated connection and pages through list calls.
package ate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Config locates ateapi and the credentials for calling it.
type Config struct {
	// Address is the gRPC target, e.g. "dns:///api.ate-system.svc:443".
	Address string
	// ServerName is the name on ateapi's serving certificate, which is also
	// the audience of TokenFile's token, e.g. "api.ate-system.svc".
	ServerName string
	// CAFile holds the servicedns trust bundle that signed ateapi's
	// certificate, usually a projected clusterTrustBundle volume.
	CAFile string
	// TokenFile holds a ServiceAccount token for ServerName, usually a
	// projected serviceAccountToken volume.
	TokenFile string
}

// roundRobin spreads calls over every ateapi replica; the Service is headless,
// so the resolver returns one address per replica.
const roundRobin = `{"loadBalancingConfig": [{"round_robin":{}}]}`

// Dial returns a connection to ateapi. It does not block on connecting.
func Dial(cfg Config) (*grpc.ClientConn, error) {
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("reading ateapi CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("ateapi CA bundle %s has no certificates; the clusterTrustBundle volume may not be populated yet", cfg.CAFile)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: cfg.ServerName}
	conn, err := grpc.NewClient(cfg.Address,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithPerRPCCredentials(tokenFile(cfg.TokenFile)),
		grpc.WithDefaultServiceConfig(roundRobin),
	)
	if err != nil {
		return nil, fmt.Errorf("dialing ateapi at %s: %w", cfg.Address, err)
	}
	return conn, nil
}

// tokenFile sends the token in a file as a bearer token, rereading it on
// every call because the kubelet rotates projected tokens in place.
type tokenFile string

func (f tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	b, err := os.ReadFile(string(f))
	if err != nil {
		return nil, fmt.Errorf("reading ateapi token: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return nil, fmt.Errorf("ateapi token file %s is empty", f)
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return true }

// Paginate calls page with each page token, starting from none, until it
// returns an empty next token or an error.
func Paginate(page func(token string) (next string, err error)) error {
	token := ""
	for {
		next, err := page(token)
		if err != nil || next == "" {
			return err
		}
		token = next
	}
}
