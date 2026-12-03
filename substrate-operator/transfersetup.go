package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/substrate-operator/broker"
	"github.com/cyverse-de/app-exposer/substrate-operator/datastore"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/substrateop"
)

// keySetTimeout bounds fetches of the actor JWT issuer's discovery document
// and keys.
const keySetTimeout = 30 * time.Second

// transferFlags configure file transfers and the data broker.
type transferFlags struct {
	brokerURL       string
	image           string
	terrainURL      string
	jwtKeyFile      string
	transferTimeout time.Duration
	issuer          string
	issuerCAFile    string
	jwksURL         string
}

func (f *transferFlags) register() {
	flag.StringVar(&f.brokerURL, "broker-url", "", "URL analyses reach the data broker at through the egress gateway, e.g. https://vice-data.cyverse.run; the edge serves the broker on its host. Empty disables file transfers")
	flag.StringVar(&f.image, "transfers-image", "", "vice-transfers image for the transfers container; pinned to a digest at startup")
	flag.StringVar(&f.terrainURL, "terrain-url", "", "Base URL of terrain, e.g. http://terrain.prod")
	flag.StringVar(&f.jwtKeyFile, "terrain-jwt-key-file", "", "Unencrypted PEM RSA key that signs DE JWTs; terrain must have its public half in accepted_keys")
	flag.DurationVar(&f.transferTimeout, "terrain-transfer-timeout", 4*time.Hour, "Bound on one file's download or upload through terrain")
	flag.StringVar(&f.issuer, "actor-jwt-issuer", "https://idp.ate-system.svc", "Issuer of the Substrate actor JWTs the broker accepts")
	flag.StringVar(&f.issuerCAFile, "actor-jwt-ca-file", "", "CA bundle for the actor JWT issuer's certificate (defaults to --ate-ca-file)")
	flag.StringVar(&f.jwksURL, "actor-jwt-jwks-url", "", "Key set URL for actor JWTs, overriding the issuer's discovery document")
}

// setup returns the transfers config and the broker, or nils when transfers
// are disabled.
func (f *transferFlags) setup(ctx context.Context, cache *state.Cache, ateCAFile string) (*substrateop.TransfersConfig, *broker.Broker, error) {
	if f.brokerURL == "" {
		log.Info("--broker-url is empty; file transfers are disabled, so analyses with inputs go to other operators")
		return nil, nil, nil
	}
	u, err := url.Parse(f.brokerURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, nil, fmt.Errorf("--broker-url %q must be an absolute http or https URL", f.brokerURL)
	}
	if u.Scheme == "http" {
		log.Warn("--broker-url is cleartext; the actor JWTs the gateway adds cross the network unencrypted")
	}
	if f.image == "" || f.terrainURL == "" || f.jwtKeyFile == "" {
		return nil, nil, errors.New("--broker-url needs --transfers-image, --terrain-url and --terrain-jwt-key-file")
	}
	img, err := images.Resolve(ctx, f.image)
	if err != nil {
		return nil, nil, fmt.Errorf("--transfers-image: %w", err)
	}
	terrain, err := url.Parse(f.terrainURL)
	if err != nil {
		return nil, nil, fmt.Errorf("--terrain-url: %w", err)
	}
	signer, err := datastore.NewSigner(f.jwtKeyFile)
	if err != nil {
		return nil, nil, err
	}

	client, err := issuerClient(cmp.Or(f.issuerCAFile, ateCAFile))
	if err != nil {
		return nil, nil, err
	}
	auth, err := broker.NewAuth(oidc.ClientContext(ctx, client), f.issuer, substrateop.BrokerAudience(u), f.jwksURL)
	if err != nil {
		return nil, nil, fmt.Errorf("discovering the actor JWT issuer %s; ate-idp-server may be unreachable or its CA not in --actor-jwt-ca-file: %w", f.issuer, err)
	}
	b := broker.New(auth, cache, datastore.NewTerrain(terrain, signer, f.transferTimeout))
	return &substrateop.TransfersConfig{BrokerURL: u, Image: img.Ref}, b, nil
}

func issuerClient(caFile string) (*http.Client, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the actor JWT issuer's CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificates", caFile)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Timeout: keySetTimeout, Transport: tr}, nil
}

// brokerHost is the Host the edge serves the broker on.
func brokerHost(t *substrateop.TransfersConfig) string {
	if t == nil {
		return ""
	}
	return t.BrokerURL.Host
}
