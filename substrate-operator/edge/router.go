package edge

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// RouterConfig locates atenet-router's CONNECT-TLS listener and the
// credentials for it.
type RouterConfig struct {
	// Address is the listener's host:port, e.g. "atenet-router.ate-system.svc:8444".
	Address string
	// ServerName is the name on the router's serving certificate.
	ServerName string
	// CAFile holds the servicedns trust bundle that signed the router's
	// certificate.
	CAFile string
	// CredFile holds the pod's podidentity certificate and key, whose SPIFFE
	// ID must be in the router's ingressAllowedSPIFFEIDs.
	CredFile string
}

// Router opens tunnels to actor ports through atenet-router.
type Router struct {
	address string
	tls     *tls.Config
}

// NewRouter returns a Router for cfg. The client certificate is reread on
// every handshake, since the kubelet rotates it in place.
func NewRouter(cfg RouterConfig) (*Router, error) {
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("reading the router CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("router CA bundle %s has no certificates; the clusterTrustBundle volume may not be populated yet", cfg.CAFile)
	}
	if _, err := tls.LoadX509KeyPair(cfg.CredFile, cfg.CredFile); err != nil {
		return nil, fmt.Errorf("loading the podidentity credential %s; the podCertificate volume may not be populated yet: %w", cfg.CredFile, err)
	}
	return &Router{
		address: cfg.Address,
		tls: &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    pool,
			ServerName: cfg.ServerName,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				c, err := tls.LoadX509KeyPair(cfg.CredFile, cfg.CredFile)
				return &c, err
			},
		},
	}, nil
}

// Dial opens a tunnel to port on the actor. The router resumes a suspended
// actor for the tunnel, but the edge proxy only dials running ones.
func (r *Router) Dial(ctx context.Context, atespace, actor string, port int) (net.Conn, error) {
	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", r.address)
	if err != nil {
		return nil, fmt.Errorf("connecting to atenet-router at %s: %w", r.address, err)
	}
	conn := tls.Client(raw, r.tls)
	br, err := connect(ctx, conn, atespace, actor, port)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

// connect asks the router for a tunnel over conn, returning the reader that
// holds any bytes the app sent behind the router's response.
func connect(ctx context.Context, conn *tls.Conn, atespace, actor string, port int) (*bufio.Reader, error) {
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("TLS handshake with atenet-router failed; a rejected client certificate usually means this pod's SPIFFE ID isn't in the router's ingressAllowedSPIFFEIDs: %w", err)
	}
	// A silent router mustn't outlast the dial's deadline.
	if dl, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(dl); err != nil {
			return nil, err
		}
	}
	dest := net.JoinHostPort(actor, strconv.Itoa(port))
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: dest},
		Host:   dest,
		Header: http.Header{"Ate-Target-Actor": {atespace + "/" + actor}},
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("sending CONNECT to atenet-router: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("reading atenet-router's CONNECT response: %w", err)
	}
	// The body isn't closed on success: it would read into the tunnel.
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Join(fmt.Errorf("atenet-router refused CONNECT to %s/%s port %d: %s", atespace, actor, port, resp.Status), resp.Body.Close())
	}
	return br, conn.SetDeadline(time.Time{})
}

// bufferedConn reads through the reader that parsed the CONNECT response, so
// bytes the app sent right behind it aren't lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
