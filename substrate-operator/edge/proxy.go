package edge

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
)

// dialTimeout bounds opening a tunnel to an actor.
const dialTimeout = 30 * time.Second

type targetKey struct{}

// target is the analysis a proxied request is bound for.
type target struct {
	id              opapi.AnalysisID
	atespace, actor string
	port            int
}

// withTarget tags r with the analysis it's bound for.
func withTarget(r *http.Request, rec *store.Record) *http.Request {
	t := target{id: rec.AnalysisID, atespace: rec.Atespace, actor: rec.Actor, port: rec.AppPort}
	return r.WithContext(context.WithValue(r.Context(), targetKey{}, t))
}

// ActorURL is the URL of port on an actor, for clients using
// ActorTransport. Atespace and actor names are DNS labels, so the dot in its
// host separates them unambiguously, and the transport pools connections per
// actor.
func ActorURL(atespace, actor string, port int) *url.URL {
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(actor+"."+atespace, strconv.Itoa(port))}
}

// parseUpstreamHost reverses ActorURL's host.
func parseUpstreamHost(addr string) (atespace, actor string, port int, err error) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", 0, err
	}
	actor, atespace, ok := strings.Cut(host, ".")
	if !ok {
		return "", "", 0, fmt.Errorf("upstream host %q doesn't name an atespace", host)
	}
	port, err = strconv.Atoi(p)
	return atespace, actor, port, err
}

// ActorTransport sends requests for ActorURLs through dial. Inside the
// router's tunnel actors speak plain HTTP.
func ActorTransport(dial DialFunc) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			atespace, actor, port, err := parseUpstreamHost(addr)
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel()
			return dial(ctx, atespace, actor, port)
		},
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
}

// newProxy returns the reverse proxy to actors.
func newProxy(dial DialFunc, activity *state.Activity) http.Handler {
	transport := ActorTransport(dial)
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := pr.In.Context().Value(targetKey{}).(target)
			pr.SetURL(ActorURL(t.atespace, t.actor, t.port))
			pr.SetXForwarded()
			// Apps build links from Host, as they did behind vice-proxy.
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		Transport: transport,
		// Flush at once, for streamed responses such as Jupyter's.
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				if rwc, ok := resp.Body.(io.ReadWriteCloser); ok {
					id := resp.Request.Context().Value(targetKey{}).(target).id
					resp.Body = &activeConn{ReadWriteCloser: rwc, touch: func() { activity.Touch(id) }}
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			t, _ := r.Context().Value(targetKey{}).(target)
			if r.Context().Err() != nil {
				return
			}
			log.Errorf("proxying %s to analysis %s failed; the app may not be listening on port %d yet, or atenet-router is unreachable: %v", r.URL.Path, t.id, t.port, err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
}

// activeConn records activity for every read or write on an upgraded
// connection, such as a WebSocket, in either direction.
type activeConn struct {
	io.ReadWriteCloser
	touch func()
}

func (c *activeConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}

func (c *activeConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Write(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}
