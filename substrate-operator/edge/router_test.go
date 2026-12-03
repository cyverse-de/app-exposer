package edge

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCredential writes a self-signed certificate and its key to one PEM
// file, the shape of a podidentity credential bundle.
func writeCredential(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	out := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeRouter accepts CONNECTs to actor "a1" in atespace "space" on port 8888,
// answers with "hello" right behind the 200, then echoes.
func fakeRouter(t *testing.T) *httptest.Server {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "a1:8888" || r.Header.Get("Ate-Target-Actor") != "space/a1" {
			http.Error(w, "no route", http.StatusForbidden)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n\r\nhello")
		_ = buf.Flush()
		_, _ = io.Copy(conn, buf)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRouterDial(t *testing.T) {
	srv := fakeRouter(t)
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cred := filepath.Join(dir, "cred.pem")
	writeCredential(t, cred)
	router, err := NewRouter(RouterConfig{Address: srv.Listener.Addr().String(), ServerName: "example.com", CAFile: ca, CredFile: cred})
	if err != nil {
		t.Fatal(err)
	}

	conn, err := router.Dial(t.Context(), "space", "a1", 8888)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(" world\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "hello world\n" {
		t.Errorf("read %q, %v; want the bytes behind the CONNECT response, then the echo", line, err)
	}

	if _, err := router.Dial(t.Context(), "space", "other", 8888); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("dial to an unrouted actor: %v, want the router's refusal", err)
	}
}

func TestNewRouterChecksCredentials(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRouter(RouterConfig{CAFile: empty, CredFile: empty}); err == nil {
		t.Error("NewRouter accepted a CA bundle with no certificates")
	}
}
